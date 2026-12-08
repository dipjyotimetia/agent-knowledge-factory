package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A tool error the server wrote without a code is a server fault, not the
// caller's: both transports answer it as internal_error with no detail, never
// as invalid_request. No handler returns one today, so the test registers a
// tool that does on a server built by the real build (and its middleware).
func TestUncodedToolErrorIsInternalOnBothTransports(t *testing.T) {
	const want = "internal_error: the request could not be processed"
	newServer := func() *mcp.Server {
		h := &handlers{log: slog.New(slog.DiscardHandler), fixed: &auth.Verified{
			Principal: auth.Principal{WorkspaceID: "ws", Role: auth.RoleAgent, ActorID: "a"},
		}}
		server := h.build(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "test.uncoded"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
			return nil, struct{}{}, errors.New("pq: relation AKIA-detail does not exist")
		})
		return server
	}
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)

	left, right := mcp.NewInMemoryTransports()
	ss, err := newServer().Connect(ctx, RedactingTransport(left), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	stdio, err := client.Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdio.Close() })

	server := newServer()
	srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	t.Cleanup(srv.Close)
	remote, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })

	for name, s := range map[string]*mcp.ClientSession{"stdio": stdio, "remote": remote} {
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "test.uncoded", Arguments: map[string]any{}})
		if err != nil || !res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; text != want {
			t.Fatalf("%s: %q", name, text)
		}
	}
}

// Tool errors are typed: the wire text is exactly "code: message", an unknown
// code fails closed to internal_error, and a wrapper around a tool error (whose
// text could quote input) never reaches the wire.
func TestToolErrorIsTypedAndFailsClosed(t *testing.T) {
	if got := toolErr("not_found", "gap not found").Error(); got != "not_found: gap not found" {
		t.Fatalf("coded: %q", got)
	}
	if got := rejectedErr("gap", "secret_detected").Error(); got != "gap rejected: secret_detected" {
		t.Fatalf("rejected: %q", got)
	}
	if got := toolErr("made_up", "detail").Error(); got != internalErrorText {
		t.Fatalf("unknown code: %q", got)
	}
	wrapped := fmt.Errorf("input %q: %w", "AKIA-secret", toolErr("forbidden", "no"))
	if got := redactRPCError(wrapped).Error(); got != "forbidden: no" {
		t.Fatalf("wrapped tool error on stdio: %q", got)
	}
	if got := redactRPCError(errors.New("forbidden: AKIA-secret")).Error(); got != internalErrorText {
		t.Fatalf("untyped coded text kept: %q", got)
	}
	handler := vetted(func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		return nil, struct{}{}, wrapped
	})
	if _, _, err := handler(t.Context(), nil, struct{}{}); err == nil || err.Error() != "forbidden: no" {
		t.Fatalf("vetted kept the wrapper: %v", err)
	}
	plain := vetted(func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		return nil, struct{}{}, errors.New("pq: AKIA-secret")
	})
	if _, _, err := plain(t.Context(), nil, struct{}{}); err == nil || err.Error() != internalErrorText {
		t.Fatalf("vetted kept an untyped error: %v", err)
	}
}
