package akf

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpProtocolVersion is the MCP revision the client asks for. The service
// negotiates 2025-11-25 and 2025-06-18.
const mcpProtocolVersion = "2025-11-25"

// mcpBackend calls the remote MCP endpoint with the official Go MCP client.
// The service is stateless: there is no session to hold, so the client keeps
// one connection object and replaces it when it closes.
type mcpBackend struct {
	base    *url.URL
	http    *http.Client
	timeout time.Duration

	mu      sync.Mutex
	session *mcp.ClientSession
	// closes counts Close calls. A dial that started before a Close must not
	// install its session after it.
	closes uint64
}

func (b *mcpBackend) Close() error {
	b.mu.Lock()
	s := b.session
	b.session = nil
	b.closes++
	b.mu.Unlock()
	b.http.CloseIdleConnections()
	if s != nil {
		return s.Close()
	}
	return nil
}

// connect returns the shared session, dialling one when there is none. The
// handshake runs without b.mu held, so a slow dial does not hold other calls
// past their own contexts. When two calls dial at once the first to finish
// wins and the other closes its duplicate session.
func (b *mcpBackend) connect(ctx context.Context) (*mcp.ClientSession, error) {
	b.mu.Lock()
	if s := b.session; s != nil {
		b.mu.Unlock()
		return s, nil
	}
	closes := b.closes
	b.mu.Unlock()

	target := *b.base
	target.Path = "/mcp"
	client := mcp.NewClient(&mcp.Implementation{Name: "akf-go-sdk", Version: "1"}, nil)
	s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: target.String(), HTTPClient: b.http, DisableStandaloneSSE: true,
	}, &mcp.ClientSessionOptions{ProtocolVersion: mcpProtocolVersion})
	if err != nil {
		return nil, err
	}

	b.mu.Lock()
	switch {
	case b.closes != closes:
		// The backend was closed while this call dialled.
		b.mu.Unlock()
		_ = s.Close() // best effort: the session was never used
		return nil, mcp.ErrConnectionClosed
	case b.session != nil:
		winner := b.session
		b.mu.Unlock()
		_ = s.Close() // best effort: the duplicate was never used
		return winner, nil
	}
	b.session = s
	b.mu.Unlock()
	return s, nil
}

func (b *mcpBackend) drop(s *mcp.ClientSession) {
	b.mu.Lock()
	if b.session == s {
		b.session = nil
	}
	b.mu.Unlock()
	_ = s.Close() // best effort: the session already failed and is replaced
}

func (b *mcpBackend) Call(ctx context.Context, op Op, in, out any) error {
	holder := &failureHolder{}
	ctx = context.WithValue(ctx, holderKey{}, holder)
	s, err := b.connect(ctx)
	if err != nil {
		return b.fail(ctx, op, holder, err)
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: string(op), Arguments: in})
	if err != nil {
		// After a refusal the SDK session may be closed. The service holds no
		// session, so starting a fresh one is cheap and always safe.
		if holder.get() != nil || errors.Is(err, mcp.ErrConnectionClosed) {
			b.drop(s)
		}
		return b.fail(ctx, op, holder, err)
	}
	if res.IsError {
		var text strings.Builder
		for _, c := range res.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				text.WriteString(t.Text)
			}
		}
		return parseToolError(string(op), text.String())
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil || res.StructuredContent == nil {
		return &Error{Op: string(op), Code: "invalid_response", Message: "the response carried no result"}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Op: string(op), Code: "invalid_response", Message: "the response could not be decoded", cause: err}
	}
	return nil
}

// fail turns a transport failure into an Error. The HTTP status the server
// answered, when there was one, is the better description.
func (b *mcpBackend) fail(ctx context.Context, op Op, holder *failureHolder, err error) error {
	if e := holder.get(); e != nil {
		e.Op = string(op)
		e.cause = err
		return e
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rpc, ok := errors.AsType[*jsonrpc.Error](err); ok {
		if op == OpSubmitEvents && rpc.Code == -32602 && strings.Contains(rpc.Message, "unknown tool") {
			// The service registers experience.submit_events only when
			// ingestion is on: REST answers the same state 503 experience_disabled.
			// The match is on the MCP library's wording; the rig test
			// TestWithRunSucceedsWhenExperienceIsDisabled pins it.
			return &Error{Op: string(op), Code: "experience_disabled", Status: 503, Message: "experience ingestion is not enabled", cause: err}
		}
		return &Error{Op: string(op), Code: rpcCode(rpc), Status: rpcStatus(rpc), Message: "the service refused the request", cause: err}
	}
	return &Error{Op: string(op), Code: "network", Message: "the request did not complete", cause: err}
}

// rpcCode names a JSON-RPC protocol error. The server answers a resource that
// does not exist (or that the caller may not see: the two are the same
// answer) with invalid params and the message "Resource not found".
func rpcCode(e *jsonrpc.Error) string {
	switch e.Code {
	case -32602:
		// The match is on the MCP library's wording; the rig test
		// Test37F_TypedSafeErrors (Get of a missing item) pins it.
		if strings.Contains(e.Message, "not found") {
			return "not_found"
		}
		return "invalid_request"
	case -32002:
		return "not_found"
	case -32600, -32601, -32700:
		return "invalid_request"
	}
	return "protocol_error"
}

func rpcStatus(e *jsonrpc.Error) int {
	switch rpcCode(e) {
	case "not_found":
		return 404
	case "invalid_request":
		return 400
	}
	return 0
}
