package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const echoSecret = "AKIA-SECRET-10"

// rawStdio is a client connection to the stdio server, wrapped as factoryd
// wraps it, that sends JSON-RPC messages exactly as given.
func rawStdio(t *testing.T) mcp.Connection {
	t.Helper()
	ctx := context.Background()
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: "banking-demo", AgentID: "qe", Reader: fakeReader{}, Retrieval: fakeReader{}, Gaps: gaps.NewMemory()})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, mcpserver.RedactingTransport(left), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	conn, err := right.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	exchange(t, conn, 1, "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}`)
	if err := conn.Write(ctx, &jsonrpc.Request{Method: "notifications/initialized", Params: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	return conn
}

func exchange(t *testing.T, conn mcp.Connection, id int64, method, params string) *jsonrpc.Response {
	t.Helper()
	ctx := context.Background()
	rid, err := jsonrpc.MakeID(float64(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, &jsonrpc.Request{ID: rid, Method: method, Params: json.RawMessage(params)}); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if resp, ok := msg.(*jsonrpc.Response); ok && resp.ID == rid {
			return resp
		}
	}
}

// Params the library cannot decode are answered without quoting them: the
// remote transport refuses the request before the library sees it, and the
// stdio transport rewrites the library's answer.
func TestUndecodableParamsAreNeverEchoed(t *testing.T) {
	bodies := map[string]string{
		"tools/call":     `{"name":"knowledge_list","_meta":"` + echoSecret + `"}`,
		"resources/read": `{"uri":["` + echoSecret + `"]}`,
	}
	conn := rawStdio(t)
	id := int64(10)
	for method, params := range bodies {
		id++
		resp := exchange(t, conn, id, method, params)
		var rpc *jsonrpc.Error
		if !errors.As(resp.Error, &rpc) || rpc.Code != jsonrpc.CodeInvalidParams || strings.Contains(rpc.Message, "AKIA") || len(rpc.Data) != 0 {
			t.Fatalf("stdio %s: %+v", method, resp.Error)
		}
	}
	r := newRig(t, nil)
	good := r.token("agent-a")
	for method, params := range bodies {
		resp, raw := r.do(r.req(http.MethodPost, good, rpc(1, method, params)))
		if resp.StatusCode != http.StatusBadRequest || strings.Contains(raw, "AKIA") || !strings.Contains(raw, "invalid_request") {
			t.Fatalf("remote %s: %d %s", method, resp.StatusCode, raw)
		}
	}
	// A well-formed call still goes through the pre-check.
	if resp, raw := r.do(r.req(http.MethodPost, good, rpc(2, "tools/call", `{"name":"knowledge_list","arguments":{},"_meta":{"k":"v"}}`))); resp.StatusCode != http.StatusOK {
		t.Fatalf("remote well-formed call: %d %s", resp.StatusCode, raw)
	}
}

// A value that passes the type check but not the typed decode is answered
// with fixed text, and integer fields carry a range in the schema.
func TestTypedDecodeFailuresAreNeverEchoed(t *testing.T) {
	r := newRig(t, nil)
	sessions := map[string]*mcp.ClientSession{"stdio": stdioSession(t, nil), "remote": r.connect(r.token("agent-a"))}
	for name, s := range sessions {
		for tool, field := range map[string]string{"knowledge_list": "limit", "knowledge_search": "limit", "knowledge_context": "token_budget", "knowledge_list_gaps": "limit"} {
			args := map[string]any{field: json.Number("99999999999999999999123456")}
			if tool != "knowledge_list" && tool != "knowledge_list_gaps" {
				args["query"] = "q"
			}
			res, err := callTool(t, s, tool, args)
			if err != nil || !res.IsError {
				t.Fatalf("%s %s: %v %+v", name, tool, err, res)
			}
			if text := toolText(t, res); text != "invalid_request: the arguments do not match the tool's input schema: field="+field+" reason=wrong_type want=integer" {
				t.Fatalf("%s %s: %q", name, tool, text)
			}
		}
		tools, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools.Tools {
			raw, _ := json.Marshal(tool.InputSchema)
			var schema struct {
				Properties map[string]map[string]any `json:"properties"`
			}
			_ = json.Unmarshal(raw, &schema)
			for prop, p := range schema.Properties {
				if p["type"] == "integer" && (p["minimum"] == nil || p["maximum"] == nil) {
					t.Errorf("%s %s.%s has no range: %s", name, tool.Name, prop, raw)
				}
			}
		}
	}
}

// An unknown tool and a missing resource are answered without the name or
// URI the caller sent.
func TestUnknownToolAndResourceAreNeverEchoed(t *testing.T) {
	r := newRig(t, nil)
	sessions := map[string]*mcp.ClientSession{"stdio": stdioSession(t, nil), "remote": r.connect(r.token("agent-a"))}
	for name, s := range sessions {
		_, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "tool-" + echoSecret, Arguments: map[string]any{}})
		var rpc *jsonrpc.Error
		if !errors.As(err, &rpc) || strings.Contains(rpc.Message, "AKIA") || !strings.Contains(rpc.Message, "unknown tool") {
			t.Fatalf("%s unknown tool: %v", name, err)
		}
		for _, uri := range []string{"kb://bank/" + echoSecret, "file:///" + echoSecret, "kb://bank/" + strings.Repeat("a", 600) + echoSecret} {
			_, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
			if !errors.As(err, &rpc) || strings.Contains(rpc.Message, "AKIA") || len(rpc.Data) != 0 || !strings.Contains(rpc.Message, "not found") {
				t.Fatalf("%s read %.40s: %v", name, uri, err)
			}
		}
		// knowledge_get answers a missing item as a coded tool error, like every
		// other tool, without the URI.
		res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "knowledge_get", Arguments: map[string]any{"uri": "kb://bank/" + echoSecret}})
		if err != nil || !res.IsError || strings.Contains(toolText(t, res), "AKIA") || !strings.HasPrefix(toolText(t, res), "not_found: ") {
			t.Fatalf("%s knowledge_get: %v %+v", name, err, res)
		}
	}
}

// Transport-level probes the library would answer by quoting the caller (an
// unknown method, a protocol version header, the standard request headers of
// a later revision, a protocol _meta key) are refused, or stripped, before the
// library sees them, and no answer carries the probe.
func TestTransportProbesAreNeverEchoed(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	probe := func(name string, req *http.Request, wantStatus int) string {
		t.Helper()
		resp, raw := r.do(req)
		if strings.Contains(raw, "AKIA") || strings.Contains(strings.ToLower(raw), "secret") {
			t.Fatalf("%s echoed the probe: %d %s", name, resp.StatusCode, raw)
		}
		if wantStatus != 0 && resp.StatusCode != wantStatus {
			t.Fatalf("%s: status %d %s", name, resp.StatusCode, raw)
		}
		return raw
	}
	for _, method := range []string{"tools/" + echoSecret, "tasks/list", echoSecret} {
		raw := probe("method "+method, r.req(http.MethodPost, good, rpc(1, method, "")), http.StatusBadRequest)
		if !strings.Contains(raw, "invalid_request") {
			t.Fatalf("method %s: %s", method, raw)
		}
	}
	// A message with no method (a response the server never asked for).
	probe("no method", r.req(http.MethodPost, good, `{"jsonrpc":"2.0","id":"`+echoSecret+`","result":{}}`), http.StatusBadRequest)
	for _, version := range []string{echoSecret, "9999-" + echoSecret, "2026-07-28"} {
		req := r.req(http.MethodPost, good, callSearch)
		req.Header.Set("MCP-Protocol-Version", version)
		raw := probe("version "+version, req, http.StatusBadRequest)
		if !strings.Contains(raw, "unsupported_protocol_version") {
			t.Fatalf("version %s: %s", version, raw)
		}
	}
	req := r.req(http.MethodPost, good, callSearch)
	req.Header.Add("MCP-Protocol-Version", "2025-06-18")
	req.Header.Add("MCP-Protocol-Version", "2025-11-25")
	probe("repeated version", req, http.StatusBadRequest)
	// The standard headers of a later revision are dropped, so a pinned
	// revision call is served normally and never quotes them.
	req = r.req(http.MethodPost, good, callSearch)
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req.Header.Set("Mcp-Method", "x-"+echoSecret)
	req.Header.Set("Mcp-Name", "x-"+echoSecret)
	req.Header.Set("Mcp-Param-Query", "x-"+echoSecret)
	probe("standard headers", req, http.StatusOK)
	for _, key := range []string{"io.modelcontextprotocol/protocolVersion", "io.modelcontextprotocol/PROTOCOLVERSION", "io.modelcontextprotocol/clientInfo"} {
		for _, method := range []string{"tools/call", "notifications/initialized", "ping"} {
			params := `{"name":"knowledge_search","arguments":{"query":"alpha"},"_meta":{"` + key + `":"` + echoSecret + `"}}`
			if method != "tools/call" {
				params = `{"_meta":{"` + key + `":"` + echoSecret + `"}}`
			}
			body := rpc(3, method, params)
			if strings.HasPrefix(method, "notifications/") {
				body = `{"jsonrpc":"2.0","method":"` + method + `","params":` + params + `}`
			}
			raw := probe("meta "+key+" "+method, r.req(http.MethodPost, good, body), http.StatusBadRequest)
			if !strings.Contains(raw, "invalid_request") {
				t.Fatalf("meta %s %s: %s", key, method, raw)
			}
		}
	}
	if n := r.store.readCount(); n != 1 {
		t.Fatalf("index reads = %d, want 1 (the standard-headers call)", n)
	}
}
