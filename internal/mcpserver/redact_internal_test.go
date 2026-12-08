package mcpserver

import (
	"context"
	"errors"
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
