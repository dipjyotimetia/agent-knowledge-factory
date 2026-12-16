package mcpserver_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const callSearch = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":"alpha"}}}`

var expectedTools = []string{
	"experience_submit_events", "knowledge_context", "knowledge_flag", "knowledge_get", "knowledge_get_gap_status",
	"knowledge_list", "knowledge_list_gaps", "knowledge_report_gap", "knowledge_search", "knowledge_submit_feedback",
}

func TestMain(m *testing.M) {
	// Keep a failing client from hanging the package.
	http.DefaultTransport.(*http.Transport).ResponseHeaderTimeout = 30 * time.Second
	m.Run()
}

// 37-A: remote MCP is off unless configured and enabled.
func Test37A_DisabledByDefault(t *testing.T) {
	if _, err := mcpserver.NewRemoteHandler(mcpserver.RemoteOptions{}); err == nil {
		t.Fatal("a zero configuration built a remote endpoint")
	}
	var cfg config.MCPHTTP
	if cfg.Enabled {
		t.Fatal("remote MCP defaults to enabled")
	}
	if err := cfg.Validate(false, ""); err != nil {
		t.Fatalf("a disabled endpoint must not demand configuration: %v", err)
	}
}

// 37-A: with valid scoped authentication a client can initialize, list tools
// and resource templates, call tools and read a resource, over the pinned
// protocol version, with no session issued.
func Test37A_RemoteInitializeListCallRead(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	s := r.connect(r.token("agent-a"))
	if got := s.InitializeResult().ProtocolVersion; got != "2025-11-25" {
		t.Fatalf("negotiated %q", got)
	}
	if s.ID() != "" {
		t.Fatalf("a session id was issued: %q", s.ID())
	}
	tools, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != strings.Join(expectedTools, ",") {
		t.Fatalf("tools = %v", names)
	}
	templates, err := s.ListResourceTemplates(ctx, nil)
	if err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "kb://{authority}/{+path}" {
		t.Fatalf("templates = %+v err=%v", templates, err)
	}

	res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "alpha"})
	if err != nil || res.IsError || !strings.Contains(toolText(t, res), "kb://bank/a/one") {
		t.Fatalf("search: err=%v res=%+v", err, res)
	}
	if strings.Contains(toolText(t, res), "kb://bank/b/one") {
		t.Fatal("search returned another workspace's item")
	}
	got, err := callTool(t, s, "knowledge_get", map[string]any{"uri": "kb://bank/a/one"})
	if err != nil || got.IsError || !strings.Contains(toolText(t, got), "alpha body") {
		t.Fatalf("get: err=%v res=%+v", err, got)
	}
	if ctxRes, err := callTool(t, s, "knowledge_context", map[string]any{"query": "alpha"}); err != nil || ctxRes.IsError {
		t.Fatalf("context: err=%v res=%+v", err, ctxRes)
	}
	read, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: "kb://bank/a/one"})
	if err != nil || len(read.Contents) != 1 || read.Contents[0].Text != "alpha body" {
		t.Fatalf("read = %+v err=%v", read, err)
	}
	rep, err := callTool(t, s, "knowledge_report_gap", map[string]any{
		"agent_run_id": "run-1", "task_kind": "testing", "category": "stale-instruction", "summary": "s", "observed": "o",
		"expected": "e", "client_event_id": "evt-1",
	})
	if err != nil || rep.IsError {
		t.Fatalf("report: err=%v %s", err, toolText(t, rep))
	}
	var gap struct{ ID, State string }
	if err := json.Unmarshal([]byte(toolText(t, rep)[strings.Index(toolText(t, rep), "{"):strings.LastIndex(toolText(t, rep), "}")+1]), &gap); err != nil && gap.ID == "" {
		// The text part and the structured part are both present; the
		// structured part is what a typed client reads.
		t.Logf("text parse: %v", err)
	}
	status, err := callTool(t, s, "knowledge_get_gap_status", map[string]any{"gap_id": structuredString(t, rep, "id")})
	if err != nil || status.IsError || !strings.Contains(toolText(t, status), `"state":"new"`) {
		t.Fatalf("status: err=%v %s", err, toolText(t, status))
	}
	ev, err := callTool(t, s, "experience_submit_events", map[string]any{"events": []any{map[string]any{"client_event_id": "e1"}}})
	if err != nil || ev.IsError {
		t.Fatalf("events: err=%v %s", err, toolText(t, ev))
	}
	// The workspace and actor of every write came from the token.
	for _, p := range r.gaps.writers() {
		if p.WorkspaceID != wsA || p.ActorID != "actor-a" || p.Role != "agent" {
			t.Fatalf("write principal = %+v", p)
		}
	}
	// And the endpoint never issued a session.
	resp, _ := r.do(r.req(http.MethodPost, r.token("agent-a"), rpc(1, "initialize",
		`{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"0"}}`)))
	if resp.Header.Get("Mcp-Session-Id") != "" {
		t.Fatal("Mcp-Session-Id was set")
	}
}

func structuredString(t *testing.T, res *mcp.CallToolResult, key string) string {
	t.Helper()
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content = %T", res.StructuredContent)
	}
	s, _ := m[key].(string)
	return s
}

// 37-B: every credential or transport failure is refused before the SDK
// handler, so no tool runs and no store is touched.
func Test37B_RejectedBeforeToolInvocation(t *testing.T) {
	r := newRig(t, func(c *config.MCPHTTP, _ *mcpserver.RemoteOptions) {
		c.AllowedOrigins = []string{"https://app.example"}
	})
	iss := r.iss
	claims := func(mod func(jwt.MapClaims)) string {
		c := iss.Claims("agent-a", allScopes...)
		mod(c)
		return iss.Sign("k1", c)
	}
	type tc struct {
		name   string
		token  string
		mod    func(*http.Request)
		status int
		code   string
	}
	good := r.token("agent-a")
	cases := []tc{
		{"no authorization", "", nil, 401, "unauthenticated"},
		{"basic scheme", "", func(q *http.Request) { q.Header.Set("Authorization", "Basic YTpi") }, 401, "unauthenticated"},
		{"token in query only", "", func(q *http.Request) { q.URL.RawQuery = "access_token=" + good }, 401, "unauthenticated"},
		{"garbage token", "not-a-token", nil, 401, "unauthenticated"},
		{"expired", claims(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), nil, 401, "unauthenticated"},
		{"wrong issuer", claims(func(c jwt.MapClaims) { c["iss"] = "https://evil.test" }), nil, 401, "unauthenticated"},
		{"wrong audience", claims(func(c jwt.MapClaims) { c["aud"] = "https://elsewhere.test/mcp" }), nil, 401, "unauthenticated"},
		{"unmapped subject", claims(func(c jwt.MapClaims) { c["sub"] = "stranger" }), nil, 401, "unauthenticated"},
		{"foreign signature", iss.Foreign(iss.Claims("agent-a", allScopes...)), nil, 401, "unauthenticated"},
		{"no scope", r.iss.Token("agent-a"), nil, 403, "insufficient_scope"},
		{"unknown scope only", r.iss.Token("agent-a", "admin", "publication:resume"), nil, 403, "insufficient_scope"},
		{"untrusted origin", good, func(q *http.Request) { q.Header.Set("Origin", "https://evil.example") }, 403, "forbidden"},
		{"null origin", good, func(q *http.Request) { q.Header.Set("Origin", "null") }, 403, "forbidden"},
		{"wildcard-looking origin", good, func(q *http.Request) { q.Header.Set("Origin", "*") }, 403, "forbidden"},
		{"two origins", good, func(q *http.Request) { q.Header["Origin"] = []string{"https://app.example", "https://app.example"} }, 403, "forbidden"},
		{"loopback origin outside dev", good, func(q *http.Request) { q.Header.Set("Origin", "http://localhost:3000") }, 403, "forbidden"},
		{"rebinding host", good, func(q *http.Request) { q.Host = "evil.test" }, 403, "forbidden"},
		{"ip host", good, func(q *http.Request) { q.Host = "127.0.0.1" }, 403, "forbidden"},
		{"no forwarded proto", good, func(q *http.Request) { q.Header.Del("X-Forwarded-Proto") }, 403, "forbidden"},
		{"forwarded http", good, func(q *http.Request) { q.Header.Set("X-Forwarded-Proto", "http") }, 403, "forbidden"},
		{"session id", good, func(q *http.Request) { q.Header.Set("Mcp-Session-Id", "0123456789abcdef0123456789abcdef") }, 404, "session_not_found"},
		{"wrong content type", good, func(q *http.Request) { q.Header.Set("Content-Type", "text/plain") }, 415, "unsupported_media_type"},
		{"batch", good, func(q *http.Request) {
			q.Body = io.NopCloser(strings.NewReader("[" + callSearch + "," + callSearch + "]"))
			q.ContentLength = -1
		}, 400, "invalid_request"},
		{"not json", good, func(q *http.Request) { q.Body = io.NopCloser(strings.NewReader("hello")); q.ContentLength = 5 }, 400, "invalid_request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := r.req(http.MethodPost, c.token, callSearch)
			if c.mod != nil {
				c.mod(req)
			}
			resp, body := r.do(req)
			if resp.StatusCode != c.status {
				t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, c.status, body)
			}
			var problem map[string]string
			if err := json.Unmarshal([]byte(body), &problem); err != nil || problem["code"] != c.code || problem["request_id"] == "" {
				t.Fatalf("body = %q", body)
			}
			if strings.Contains(body, good) || strings.Contains(body, c.token) && c.token != "" {
				t.Fatal("the response echoed a token")
			}
			if resp.StatusCode == http.StatusUnauthorized || c.code == "insufficient_scope" {
				www := resp.Header.Get("WWW-Authenticate")
				if !strings.HasPrefix(www, "Bearer") || !strings.Contains(www, `resource_metadata="https://akf.test/.well-known/oauth-protected-resource/mcp"`) {
					t.Fatalf("WWW-Authenticate = %q", www)
				}
			}
		})
	}
	if n := r.store.readCount(); n != 0 {
		t.Fatalf("a refused request reached the index %d times", n)
	}
	if n := len(r.gaps.writers()); n != 0 {
		t.Fatalf("a refused request wrote %d times", n)
	}
	if strings.Contains(r.logs.String(), good) {
		t.Fatal("the log holds a bearer token")
	}

	// An allowlisted origin and a trailing default port are accepted.
	req := r.req(http.MethodPost, good, callSearch)
	req.Header.Set("Origin", "https://app.example")
	req.Host = publicHost + ":443"
	if resp, body := r.do(req); resp.StatusCode != http.StatusOK {
		t.Fatalf("allowlisted origin: %d %s", resp.StatusCode, body)
	}
	if got := r.remote.Stats()["unauthenticated"]; got < 8 {
		t.Fatalf("unauthenticated counter = %d", got)
	}
}

// 37-B: an unauthenticated request of any method is refused with 401 before the
// method or the session is considered, and an authenticated one for a method
// the endpoint does not serve gets 405. There is no event stream to resume.
func Test37B_MethodsAndStreams(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut, http.MethodPatch, http.MethodOptions, http.MethodHead} {
		resp, _ := r.do(r.req(method, "", ""))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s = %d", method, resp.StatusCode)
		}
		req := r.req(method, good, "")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Last-Event-ID", "stream_1")
		resp, _ = r.do(req)
		if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST" {
			t.Fatalf("%s = %d allow=%q", method, resp.StatusCode, resp.Header.Get("Allow"))
		}
		for h := range resp.Header {
			if strings.HasPrefix(strings.ToLower(h), "access-control-") {
				t.Fatalf("%s answered with CORS header %s", method, h)
			}
		}
	}
}

// 37-B: JSON-RPC level errors are returned as JSON-RPC errors and never run a
// tool: an unknown method, an unknown tool, and a malformed parameter.
func Test37B_UnsupportedMethodAndTool(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	call := func(body string) map[string]any {
		resp, raw := r.do(r.req(http.MethodPost, good, body))
		var out map[string]any
		if resp.StatusCode == http.StatusBadRequest {
			// The SDK refuses a method the server does not implement before
			// it reaches any handler.
			return map[string]any{"error": raw}
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, raw)
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("not json: %q", raw)
		}
		return out
	}
	for _, body := range []string{
		rpc(1, "completion/complete", ""),
		rpc(2, "resources/subscribe", `{"uri":"kb://bank/a/one"}`),
		rpc(4, "tasks/list", ""),
		rpc(5, "no/such/method", ""),
	} {
		out := call(body)
		if out["error"] == nil {
			t.Fatalf("%s: no error: %v", body, out)
		}
	}
	// A tool that does not exist, including every name an attacker might try.
	for _, name := range []string{"publication.resume", "publication.rollback", "git.merge", "knowledge.rollback", "source.search", "curator.open_pr", "../knowledge_get"} {
		out := call(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`)
		if out["error"] == nil {
			if res, _ := out["result"].(map[string]any); res == nil || res["isError"] != true {
				t.Fatalf("%s was served: %v", name, out)
			}
		}
	}
	// Invalid arguments fail validation before the handler runs.
	out := call(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":5}}}`)
	if res, _ := out["result"].(map[string]any); out["error"] == nil && (res == nil || res["isError"] != true) {
		t.Fatalf("invalid arguments were accepted: %v", out)
	}
	if n := r.store.readCount(); n != 0 {
		t.Fatalf("index reads = %d", n)
	}
}

// 37-B: a protocol version the endpoint does not support is refused, not
// silently served under another version.
func Test37B_UnsupportedProtocolVersionHeader(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	for _, version := range []string{"2024-11-05", "2025-03-26", "1999-01-01"} {
		req := r.req(http.MethodPost, good, callSearch)
		req.Header.Set("MCP-Protocol-Version", version)
		if resp, body := r.do(req); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("version %s = %d %s", version, resp.StatusCode, body)
		}
	}
	// A revision newer than the pinned list is not served either.
	req := r.req(http.MethodPost, good, callSearch)
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	resp, body := r.do(req)
	if resp.StatusCode == http.StatusOK && strings.Contains(body, `"results"`) {
		t.Fatalf("an unpinned protocol revision reached a tool: %s", body)
	}
	if r.store.readCount() != 0 {
		t.Fatal("an unsupported protocol version reached the index")
	}
}

// 37-B/37-G: a tool never takes the workspace from the model. A supplied
// workspace must match the credential, and it is the credential that selects
// what is read and who is recorded as the writer.
func Test37G_WorkspaceAndActorFromCredentialOnly(t *testing.T) {
	r := newRig(t, nil)
	a := r.connect(r.token("agent-a"))
	b := r.connect(r.token("agent-b"))

	for _, tool := range []struct {
		name string
		args map[string]any
	}{
		{"knowledge_search", map[string]any{"query": "x", "workspace_id": wsB}},
		{"knowledge_context", map[string]any{"query": "x", "workspace_id": wsB}},
		{"knowledge_get", map[string]any{"uri": "kb://bank/b/one", "workspace_id": wsB}},
		{"knowledge_get_gap_status", map[string]any{"gap_id": "x", "workspace_id": wsB}},
		{"knowledge_submit_feedback", map[string]any{"knowledge_uri": "kb://bank/b/one", "revision": "r", "observation": "o", "workspace_id": wsB}},
		{"knowledge_report_gap", map[string]any{"workspace_id": wsB, "agent_run_id": "r", "task_kind": "t", "category": "stale-instruction",
			"summary": "s", "observed": "o", "expected": "e", "client_event_id": "c"}},
		{"experience_submit_events", map[string]any{"workspace_id": wsB, "events": []any{map[string]any{"client_event_id": "e"}}}},
		{"knowledge_flag", map[string]any{"workspace_id": wsB, "run_id": "r", "client_event_id": "f", "reason": "re_ask", "sequence": 1, "occurred_at": "2026-11-02T11:00:00Z"}},
	} {
		res, err := callTool(t, a, tool.name, tool.args)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("%s accepted another workspace", tool.name)
		}
		if err == nil && strings.Contains(toolText(t, res), wsB) && !strings.Contains(toolText(t, res), "does not match") {
			t.Fatalf("%s error leaked a workspace id: %s", tool.name, toolText(t, res))
		}
	}
	if n := len(r.gaps.writers()); n != 0 {
		t.Fatalf("a cross-workspace call wrote %d times", n)
	}
	if n := r.events.batches; n != 0 {
		t.Fatalf("a cross-workspace call ingested %d batches", n)
	}
	for _, ws := range r.store.readWorkspaces() {
		if ws == wsB {
			t.Fatal("agent-a caused a read in workspace b")
		}
	}

	// Each principal reads and writes only its own workspace.
	var wg sync.WaitGroup
	for _, c := range []struct {
		s     *mcp.ClientSession
		ws    string
		actor string
	}{{a, wsA, "actor-a"}, {b, wsB, "actor-b"}} {
		for i := range 10 {
			wg.Go(func() {
				id := c.actor + "-" + itoa(i)
				res, err := callTool(t, c.s, "knowledge_report_gap", map[string]any{
					"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o", "expected": "e", "client_event_id": id})
				if err != nil || res.IsError {
					t.Errorf("report: %v", err)
				}
			})
		}
	}
	wg.Wait()
	counts := map[string]int{}
	for _, p := range r.gaps.writers() {
		counts[p.WorkspaceID+"/"+p.ActorID]++
		if (p.WorkspaceID == wsA) != (p.ActorID == "actor-a") {
			t.Fatalf("workspace and actor disagree: %+v", p)
		}
	}
	if counts[wsA+"/actor-a"] != 10 || counts[wsB+"/actor-b"] != 10 {
		t.Fatalf("writers = %v", counts)
	}

	// A gap id from workspace A is not visible to workspace B.
	res, err := callTool(t, a, "knowledge_report_gap", map[string]any{
		"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o", "expected": "e", "client_event_id": "secret-gap"})
	if err != nil || res.IsError {
		t.Fatal(err)
	}
	gapID := structuredString(t, res, "id")
	other, err := callTool(t, b, "knowledge_get_gap_status", map[string]any{"gap_id": gapID})
	if err == nil && !other.IsError {
		t.Fatalf("workspace b read workspace a's gap: %s", toolText(t, other))
	}
	// Workspace b cannot read a's item by URI, as a tool or a resource.
	if res, err := callTool(t, b, "knowledge_get", map[string]any{"uri": "kb://bank/a/one"}); err == nil && !res.IsError {
		t.Fatal("tool read crossed workspaces")
	}
	if _, err := b.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "kb://bank/a/one"}); err == nil {
		t.Fatal("resource read crossed workspaces")
	}
	// A release session from workspace a is no use in workspace b.
	search, err := callTool(t, a, "knowledge_search", map[string]any{"query": "x"})
	if err != nil {
		t.Fatal(err)
	}
	sid := structuredString(t, search, "release_session_id")
	if res, err := callTool(t, b, "knowledge_search", map[string]any{"query": "x", "release_session_id": sid}); err == nil && !res.IsError {
		t.Fatal("a release session crossed workspaces")
	}
}

// 37-B: scopes gate the tools. A read-only credential cannot report or submit.
func Test37B_ScopeEnforcedPerTool(t *testing.T) {
	r := newRig(t, nil)
	// reader-a is capped to knowledge:read by its allowlist entry, whatever the
	// token claims.
	s := r.connect(r.token("reader-a"))
	if res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "x"}); err != nil || res.IsError {
		t.Fatalf("read scope: %v", err)
	}
	for name, args := range map[string]map[string]any{
		"knowledge_report_gap": {"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o",
			"expected": "e", "client_event_id": "c"},
		"knowledge_submit_feedback": {"knowledge_uri": "kb://bank/a/one", "revision": "r", "observation": "o"},
		"experience_submit_events":  {"events": []any{map[string]any{"client_event_id": "e"}}},
		"knowledge_flag":            {"run_id": "r", "client_event_id": "f", "reason": "re_ask", "sequence": 1, "occurred_at": "2026-11-02T11:00:00Z"},
	} {
		res, err := callTool(t, s, name, args)
		if err == nil && (res == nil || !res.IsError || !strings.Contains(toolText(t, res), "insufficient_scope")) {
			t.Fatalf("%s ran without its scope: %v", name, res)
		}
	}
	if len(r.gaps.writers()) != 0 || r.events.batches != 0 {
		t.Fatal("a tool without its scope wrote")
	}
	// A token narrower than the allowlist: report-only cannot read.
	w := r.connect(r.iss.Token("agent-a", auth.ScopeKnowledgeReport))
	if res, err := callTool(t, w, "knowledge_search", map[string]any{"query": "x"}); err == nil && (res == nil || !res.IsError) {
		t.Fatal("search ran without knowledge:read")
	}
	if _, err := w.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "kb://bank/a/one"}); err == nil {
		t.Fatal("resource read ran without knowledge:read")
	}
}

// 37-C: the tool list is the unprivileged agent set. Nothing writes Git,
// searches a source host, controls publication or reads a candidate.
func Test37C_NoPrivilegedTools(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tool := range tools.Tools {
		got = append(got, tool.Name)
		lower := strings.ToLower(tool.Name + " " + tool.Description)
		for _, bad := range []string{"merge", "pull request", "rollback", "quarantine", "resume", "promote", "candidate", "publication", "execute", "shell"} {
			if strings.Contains(lower, bad) && !strings.Contains(lower, "never") && !strings.Contains(lower, "not ") {
				t.Errorf("tool %s mentions %q: %s", tool.Name, bad, tool.Description)
			}
		}
		props, _ := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
		for field := range props {
			switch field {
			case "actor_id", "role", "candidate", "candidate_id", "release_id", "branch", "sha":
				t.Errorf("tool %s lets the model set %s", tool.Name, field)
			}
		}
	}
	if strings.Join(got, ",") != strings.Join(expectedTools, ",") {
		t.Fatalf("tools = %v", got)
	}
	if prompts, err := s.ListPrompts(context.Background(), nil); err == nil && len(prompts.Prompts) != 0 {
		t.Fatalf("prompts = %v", prompts.Prompts)
	}
	if res, err := s.ListResources(context.Background(), nil); err == nil && len(res.Resources) != 0 {
		t.Fatalf("concrete resources = %v", res.Resources)
	}
}

// 37-C: a resource URI that is not a plain kb://{authority}/{path} cannot reach
// the index at all, and a well-formed one for a name that does not exist or
// belongs to another workspace is simply not found.
func Test37C_ResourceURIGuarding(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	unsafe := []string{
		"kb://bank/../b/one", "kb://bank/a/../../etc/passwd", "kb://bank/a/%2e%2e/one", "kb://bank/a/%2fone", "kb://bank//a/one",
		"kb://bank/a//one", "kb://bank/./a/one", "kb:///a/one", "kb://user@bank/a/one", "kb://bank:8080/a/one", "kb://ba nk/a/one",
		"kb://bank/a/one?x=1", "kb://bank/a/one#f", "kb://bank/a\\one", "kb://bank/a/one\n", "kb://bank/", "kb://bank",
		"kb://" + strings.Repeat("a", 64) + "/x", "kb://bank/" + strings.Repeat("a", 600), "kb://Bank/../x",
		"file:///etc/passwd", "http://127.0.0.1/", "kb:/bank/a/one", "KB://bank/a/one",
	}
	for _, uri := range unsafe {
		if _, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri}); err == nil {
			t.Fatalf("resource %q was read", uri)
		}
		res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("knowledge_get served %q", uri)
		}
	}
	if n := r.store.readCount(); n != 0 {
		t.Fatalf("an unsafe URI reached the index %d times", n)
	}
	// Well-formed but mismatched authority, or another workspace's path.
	for _, uri := range []string{"kb://other/a/one", "kb://bank/b/one", "kb://bank/a/two"} {
		if _, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri}); err == nil {
			t.Fatalf("resource %q resolved", uri)
		}
	}
	// A guessed revision does not select a historical read.
	for _, rev := range []string{"deadbeefdeadbeef", "candidate:00000000-0000-0000-0000-000000000000", "sha-b", "HEAD"} {
		res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": "kb://bank/a/one", "revision": rev})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("revision %q was honoured", rev)
		}
	}
}

// 37-C: a changed release is reported as revision_changed and the agent must
// restart. The error is the same over HTTP and stdio.
func Test37C_RevisionChangedOverHTTP(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "x", "release_session_id": "rel-old"})
	if err != nil || !res.IsError || !strings.Contains(toolText(t, res), "revision_changed") {
		t.Fatalf("search: err=%v %v", err, res)
	}
	res, err = callTool(t, s, "knowledge_context", map[string]any{"query": "x", "release_session_id": "rel-old"})
	if err != nil || !res.IsError || !strings.Contains(toolText(t, res), "revision_changed") {
		t.Fatalf("context: err=%v %v", err, res)
	}
}

// 37-D: duplicate gap reports and duplicate events return the same receipts.
func Test37D_DuplicatesAreIdempotent(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	args := map[string]any{"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o",
		"expected": "e", "client_event_id": "same"}
	first, err := callTool(t, s, "knowledge_report_gap", args)
	if err != nil || first.IsError {
		t.Fatal(err)
	}
	second, err := callTool(t, s, "knowledge_report_gap", args)
	if err != nil || second.IsError {
		t.Fatal(err)
	}
	if structuredString(t, first, "id") != structuredString(t, second, "id") {
		t.Fatal("a repeated report made a second gap")
	}
	batch := map[string]any{"events": []any{map[string]any{"client_event_id": "ev-1"}, map[string]any{"client_event_id": "ev-2"}}}
	one, err := callTool(t, s, "experience_submit_events", batch)
	if err != nil || one.IsError {
		t.Fatalf("events: %v %s", err, toolText(t, one))
	}
	two, err := callTool(t, s, "experience_submit_events", batch)
	if err != nil || two.IsError {
		t.Fatal(err)
	}
	counts := func(res *mcp.CallToolResult) map[string]any {
		return res.StructuredContent.(map[string]any)["counts"].(map[string]any)
	}
	if counts(one)["accepted"] != json.Number("2") || counts(two)["duplicate"] != json.Number("2") {
		t.Fatalf("counts one=%v two=%v", counts(one), counts(two))
	}
	rcpt := func(res *mcp.CallToolResult) string {
		return res.StructuredContent.(map[string]any)["receipts"].([]any)[0].(map[string]any)["receipt_id"].(string)
	}
	if rcpt(one) != rcpt(two) {
		t.Fatal("a repeated event got a new receipt")
	}
	// Another actor's identical event ID is a different event.
	other := r.connect(r.token("agent-a2"))
	third, err := callTool(t, other, "experience_submit_events", batch)
	if err != nil || third.IsError || counts(third)["accepted"] != json.Number("2") {
		t.Fatalf("a second actor's events were treated as duplicates: %v", third)
	}
	for _, p := range r.events.principal {
		if p.Role != "agent" || p.ActorID == "" {
			t.Fatalf("ingest principal = %+v", p)
		}
	}
}

// 37-D: cancelling a call stops the work and releases its slot.
func Test37D_CancellationReleasesResources(t *testing.T) {
	r := newRig(t, nil)
	r.store.block = make(chan struct{})
	r.store.inside = make(chan struct{}, 4)
	s := r.connect(r.token("agent-a"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_search", Arguments: map[string]any{"query": "x"}})
		done <- err
	}()
	<-r.store.inside
	if r.remote.InFlight() != 1 {
		t.Fatalf("in flight = %d", r.remote.InFlight())
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled call reported success")
	}
	select {
	case <-r.store.cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the cancellation never reached the store")
	}
	// The client may also post a cancellation notification, so the number of
	// completed requests is not a reliable signal. Wait for the slot itself.
	if n := waitIdle(r.remote, 10*time.Second); n != 0 {
		t.Fatalf("a cancelled call left %d in flight", n)
	}
}

// waitIdle polls until no tool call is in flight or the limit passes, and
// returns the last count it saw.
func waitIdle(remote *mcpserver.Remote, limit time.Duration) int {
	deadline := time.Now().Add(limit)
	for {
		n := remote.InFlight()
		if n == 0 || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 37-D: a call that outlives the request timeout is ended by the server.
func Test37D_RequestTimeout(t *testing.T) {
	r := newRig(t, func(_ *config.MCPHTTP, o *mcpserver.RemoteOptions) { o.Timeout = 100 * time.Millisecond })
	r.store.block = make(chan struct{})
	s := r.connect(r.token("agent-a"))
	res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "x"})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("a call that timed out reported success")
	}
	select {
	case <-r.store.cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the deadline never reached the store")
	}
	if n := waitIdle(r.remote, 10*time.Second); n != 0 {
		t.Fatalf("a timed-out call left %d in flight", n)
	}
}

// 37-D: the tool-call quota is per actor, counts only calls that do work, and
// refills with time. Excess calls never reach a tool.
func Test37D_RateLimitPerActor(t *testing.T) {
	r := newRig(t, func(c *config.MCPHTTP, _ *mcpserver.RemoteOptions) { c.ToolCallsPerMinute = 3 })
	a, a2 := r.token("agent-a"), r.token("agent-a2")
	send := func(tok string) *reply {
		resp, _ := r.do(r.req(http.MethodPost, tok, callSearch))
		return resp
	}
	for i := range 3 {
		if resp := send(a); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d = %d", i, resp.StatusCode)
		}
	}
	before := r.store.readCount()
	resp := send(a)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over quota = %d retry-after=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if r.store.readCount() != before {
		t.Fatal("a rate-limited call reached the index")
	}
	// Listing tools and initializing are not tool calls and are not counted.
	for range 5 {
		if resp, _ := r.do(r.req(http.MethodPost, a, rpc(1, "tools/list", ""))); resp.StatusCode != http.StatusOK {
			t.Fatalf("tools/list = %d", resp.StatusCode)
		}
	}
	// Another actor in the same workspace has its own quota.
	if resp := send(a2); resp.StatusCode != http.StatusOK {
		t.Fatalf("another actor was limited: %d", resp.StatusCode)
	}
	r.clock.Advance(21 * time.Second) // one token at 3 per minute
	if resp := send(a); resp.StatusCode != http.StatusOK {
		t.Fatalf("quota did not refill: %d", resp.StatusCode)
	}
	if resp := send(a); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("refill was larger than the rate: %d", resp.StatusCode)
	}
	// A repeated or case-variant routing key is refused: the quota parser and
	// the SDK must never read different methods out of one body.
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping","method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":"x"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"ping","params":{"name":"knowledge_search","arguments":{"query":"x"}}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"knowledge_search","Name":"x"}}`,
		`{"jsonrpc":"2.0","id":1,"ID":2,"method":"tools/call","params":{"name":"knowledge_search"}}`,
	} {
		if resp, _ := r.do(r.req(http.MethodPost, a, body)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("ambiguous body %s = %d, want 400", body, resp.StatusCode)
		}
	}
}

// 37-D: in-flight calls per actor are bounded and excess calls are refused, not
// queued.
func Test37D_ConcurrencyLimit(t *testing.T) {
	r := newRig(t, func(c *config.MCPHTTP, _ *mcpserver.RemoteOptions) { c.MaxConcurrentCalls = 2 })
	r.store.block = make(chan struct{})
	r.store.inside = make(chan struct{}, 8)
	a := r.token("agent-a")
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			resp, _ := r.do(r.req(http.MethodPost, a, callSearch))
			if resp.StatusCode != http.StatusOK {
				t.Errorf("held call = %d", resp.StatusCode)
			}
		})
	}
	<-r.store.inside
	<-r.store.inside
	resp, body := r.do(r.req(http.MethodPost, a, callSearch))
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "too_many_requests") {
		t.Fatalf("third call = %d %s", resp.StatusCode, body)
	}
	// Another actor is unaffected.
	other := make(chan int, 1)
	go func() {
		resp, _ := r.do(r.req(http.MethodPost, r.token("agent-a2"), callSearch))
		other <- resp.StatusCode
	}()
	<-r.store.inside
	close(r.store.block)
	if code := <-other; code != 200 {
		t.Fatalf("another actor = %d", code)
	}
	wg.Wait()
	if resp, _ := r.do(r.req(http.MethodPost, a, callSearch)); resp.StatusCode != http.StatusOK {
		t.Fatalf("a freed slot was not reusable: %d", resp.StatusCode)
	}
	if n := r.remote.InFlight(); n != 0 {
		t.Fatalf("in flight = %d", n)
	}
}

// 37-D: there are no sessions, so there is nothing to expire or leak. A client
// holding an old session id is told it is gone and can start over.
func Test37D_StaleSessionAndRecovery(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	req := r.req(http.MethodPost, good, rpc(1, "tools/list", ""))
	req.Header.Set("Mcp-Session-Id", "expired-session")
	resp, body := r.do(req)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "session_not_found") {
		t.Fatalf("stale session = %d %s", resp.StatusCode, body)
	}
	s := r.connect(good)
	if res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "x"}); err != nil || res.IsError {
		t.Fatalf("fresh session: %v", err)
	}
	// A session id never substitutes for a token.
	req = r.req(http.MethodPost, "", rpc(1, "tools/list", ""))
	req.Header.Set("Mcp-Session-Id", "expired-session")
	if resp, _ := r.do(req); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("session id alone = %d", resp.StatusCode)
	}
}

// 37-D: request size limits apply to Content-Length and to chunked bodies.
func Test37D_RequestSizeLimit(t *testing.T) {
	r := newRig(t, func(c *config.MCPHTTP, _ *mcpserver.RemoteOptions) { c.MaxRequestBytes = 2048 })
	good := r.token("agent-a")
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"knowledge_search","arguments":{"query":"` + strings.Repeat("x", 4096) + `"}}}`
	resp, body := r.do(r.req(http.MethodPost, good, big))
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(body, "payload_too_large") {
		t.Fatalf("content-length = %d %s", resp.StatusCode, body)
	}
	req := r.req(http.MethodPost, good, "")
	req.Body = io.NopCloser(io.MultiReader(strings.NewReader(big)))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	resp, _ = r.do(req)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked = %d", resp.StatusCode)
	}
	if r.store.readCount() != 0 {
		t.Fatal("an oversize request reached the index")
	}
}

// 37-E: the endpoint speaks the pinned protocol revisions. Initialize
// negotiates inside the pinned list, never the SDK's newer revisions, and
// issues no session.
func Test37E_ProtocolConformance(t *testing.T) {
	r := newRig(t, nil)
	good := r.token("agent-a")
	init := func(version string) map[string]any {
		resp, raw := r.do(r.req(http.MethodPost, good, rpc(1, "initialize",
			`{"protocolVersion":"`+version+`","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`)))
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Mcp-Session-Id") != "" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("initialize %s: %d session=%q type=%q", version, resp.StatusCode, resp.Header.Get("Mcp-Session-Id"), resp.Header.Get("Content-Type"))
		}
		var out struct {
			Result map[string]any `json:"result"`
			Error  any            `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Result == nil {
			t.Fatalf("initialize %s = %s", version, raw)
		}
		return out.Result
	}
	for version, want := range map[string]string{
		"2025-11-25": "2025-11-25",
		"2025-06-18": "2025-06-18",
		"2024-11-05": "2025-11-25", // not supported: the server answers with one it does
		"2026-07-28": "2025-11-25", // newer than the pin: not enabled
		"2099-01-01": "2025-11-25",
	} {
		res := init(version)
		if res["protocolVersion"] != want {
			t.Fatalf("initialize %s negotiated %v, want %s", version, res["protocolVersion"], want)
		}
		caps, _ := res["capabilities"].(map[string]any)
		if caps["tools"] == nil || caps["resources"] == nil {
			t.Fatalf("capabilities = %v", caps)
		}
		if caps["prompts"] != nil || caps["completions"] != nil {
			t.Fatalf("capabilities advertise more than the server serves: %v", caps)
		}
		if info, _ := res["serverInfo"].(map[string]any); info["name"] != "agent-knowledge-factory" {
			t.Fatalf("serverInfo = %v", info)
		}
	}
	// Methods behave as JSON-RPC requires.
	resp, raw := r.do(r.req(http.MethodPost, good, rpc(7, "ping", "")))
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, `"id":7`) || !strings.Contains(raw, `"result"`) {
		t.Fatalf("ping = %d %s", resp.StatusCode, raw)
	}
	resp, _ = r.do(r.req(http.MethodPost, good, `{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification = %d", resp.StatusCode)
	}
	resp, raw = r.do(r.req(http.MethodPost, good, rpc(8, "resources/templates/list", "")))
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, "kb://{authority}/{+path}") {
		t.Fatalf("templates = %d %s", resp.StatusCode, raw)
	}
	resp, raw = r.do(r.req(http.MethodPost, good, rpc(9, "unknown/method", "")))
	if resp.StatusCode != http.StatusBadRequest && !strings.Contains(raw, "-32601") {
		t.Fatalf("unknown method = %d %s", resp.StatusCode, raw)
	}
	resp, _ = r.do(r.req(http.MethodPost, good, `{"jsonrpc":"2.0","id":1,"method":"tools/list"`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("truncated json = %d", resp.StatusCode)
	}
	// Accept must allow both representations, per the transport.
	req := r.req(http.MethodPost, good, rpc(1, "tools/list", ""))
	req.Header.Set("Accept", "text/html")
	if resp, _ := r.do(req); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad accept = %d", resp.StatusCode)
	}
}

// 37-E: protected resource metadata (RFC 9728) names this resource and the
// configured authorization server, is served only for the allowed host, has no
// CORS headers and does not exist in static development mode.
func Test37E_ProtectedResourceMetadata(t *testing.T) {
	r := newRig(t, nil)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		req, _ := http.NewRequest(http.MethodGet, r.srv.URL+path, nil)
		req.Host = publicHost
		resp, body := r.do(req)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d", path, resp.StatusCode)
		}
		var meta struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
			Scopes   []string `json:"scopes_supported"`
			Methods  []string `json:"bearer_methods_supported"`
		}
		if err := json.Unmarshal([]byte(body), &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Resource != "https://akf.test/mcp" || len(meta.Servers) != 1 || meta.Servers[0] != r.iss.Name ||
			strings.Join(meta.Scopes, " ") != "knowledge:read knowledge:report experience:write" || meta.Methods[0] != "header" {
			t.Fatalf("metadata = %+v", meta)
		}
		for h := range resp.Header {
			if strings.HasPrefix(strings.ToLower(h), "access-control-") {
				t.Fatalf("metadata carries CORS header %s", h)
			}
		}
		if strings.Contains(body, "jwks") || strings.Contains(body, "issuer.test/jwks") {
			t.Fatal("metadata leaks the key set URL")
		}
	}
	req, _ := http.NewRequest(http.MethodGet, r.srv.URL+"/.well-known/oauth-protected-resource", nil)
	req.Host = "evil.test"
	if resp, _ := r.do(req); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign host = %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, r.srv.URL+"/.well-known/oauth-protected-resource", nil)
	req.Host = publicHost
	if resp, _ := r.do(req); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST metadata = %d", resp.StatusCode)
	}
}

// 37-E: behind a reverse proxy, forwarded headers are believed only from a
// configured proxy.
func Test37E_UntrustedPeerCannotClaimHTTPS(t *testing.T) {
	r := newRig(t, func(c *config.MCPHTTP, _ *mcpserver.RemoteOptions) {
		c.TLS.TrustedProxies = []string{"10.1.2.3"} // the test client is 127.0.0.1
	})
	resp, _ := r.do(r.req(http.MethodPost, r.token("agent-a"), callSearch))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an untrusted peer asserting X-Forwarded-Proto: https got %d", resp.StatusCode)
	}
	if r.store.readCount() != 0 {
		t.Fatal("the request reached the index")
	}
}

// 37-F/37-B: the log records identities and outcomes, not credentials,
// arguments or bodies.
func Test37B_LogsHoldNoSecrets(t *testing.T) {
	r := newRig(t, nil)
	tok := r.token("agent-a")
	s := r.connect(tok)
	secret := "super-secret-observation-text-1234"
	_, _ = callTool(t, s, "knowledge_submit_feedback", map[string]any{"knowledge_uri": "kb://bank/a/one", "revision": "r", "observation": secret})
	_, _ = callTool(t, s, "knowledge_search", map[string]any{"query": secret})
	r.do(r.req(http.MethodPost, "bad.token.value", callSearch))
	logs := r.logs.String()
	for _, banned := range []string{tok, secret, "bad.token.value", "Bearer"} {
		if strings.Contains(logs, banned) {
			t.Fatalf("log contains %q", banned)
		}
	}
	for _, want := range []string{"request_id=", "workspace=ws-a", "actor=actor-a", "tool=knowledge_search", "outcome=unauthenticated"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
}

// 37-A: stdio stays what it was: the six earlier tools and no experience
// tool, which experience ingestion decided against. Only the remote server offers it.
func Test37A_StdioToolListUnchanged(t *testing.T) {
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: wsA, ActorID: "local-actor", Reader: newStore(), Retrieval: newStore(), Gaps: newDedupGaps()})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(context.Background(), left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	s, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	tools, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	want := "knowledge_context,knowledge_get,knowledge_get_gap_status,knowledge_list,knowledge_list_gaps,knowledge_report_gap,knowledge_search,knowledge_submit_feedback"
	if strings.Join(names, ",") != want {
		t.Fatalf("stdio tools = %v", names)
	}
	if res, err := callTool(t, s, "experience_submit_events", map[string]any{"events": []any{map[string]any{"client_event_id": "e"}}}); err == nil && !res.IsError {
		t.Fatal("stdio accepted an experience submission")
	}
	if res, err := callTool(t, s, "knowledge_flag", map[string]any{"run_id": "r", "client_event_id": "f", "reason": "re_ask", "sequence": 1, "occurred_at": "2026-11-02T11:00:00Z"}); err == nil && !res.IsError {
		t.Fatal("stdio accepted a flag")
	}
}

// A token the verifier accepts inside its clock skew is served: the SDK's
// strict expiry check does not refuse it with a plain-text 401.
func TestTokenInsideClockSkewIsServed(t *testing.T) {
	r := newRig(t, nil)
	c := r.iss.Claims("agent-a", allScopes...)
	c["exp"] = time.Now().Add(-2 * time.Second).Unix()
	resp, raw := r.do(r.req(http.MethodPost, r.iss.Sign("k1", c), callSearch))
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, `"results"`) {
		t.Fatalf("token inside skew: %d %s", resp.StatusCode, raw)
	}
}

// knowledge_flag sends exactly one human.flagged event with the enumerated
// reason and nothing else, under the credential's principal (ADR 0025).
func TestFlagToolSendsOneReasonOnlyEvent(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	args := map[string]any{"run_id": "run-f", "client_event_id": "flag-1", "reason": "knowledge_wrong", "sequence": 4, "occurred_at": "2026-11-02T11:00:00Z"}
	res, err := callTool(t, s, "knowledge_flag", args)
	if err != nil || res.IsError {
		t.Fatalf("flag: %v %s", err, toolText(t, res))
	}
	receipt, _ := res.StructuredContent.(map[string]any)["receipt"].(map[string]any)
	if receipt["status"] != "accepted" || receipt["client_event_id"] != "flag-1" {
		t.Fatalf("receipt = %v", res.StructuredContent)
	}
	r.events.mu.Lock()
	raw, principal := r.events.raw[len(r.events.raw)-1], r.events.principal[len(r.events.principal)-1]
	r.events.mu.Unlock()
	var batch struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(raw, &batch); err != nil || len(batch.Events) != 1 {
		t.Fatalf("batch = %s %v", raw, err)
	}
	ev := batch.Events[0]
	if ev["event_type"] != "human.flagged" || ev["flag_reason"] != "knowledge_wrong" || ev["run_id"] != "run-f" {
		t.Fatalf("event = %v", ev)
	}
	for _, key := range []string{"correction_text", "knowledge_refs", "workspace_id", "actor_id"} {
		if _, ok := ev[key]; ok {
			t.Fatalf("flag event carries %s: %v", key, ev)
		}
	}
	if principal.WorkspaceID != wsA || principal.ActorID != "actor-a" {
		t.Fatalf("principal = %+v", principal)
	}
	if again, err := callTool(t, s, "knowledge_flag", args); err != nil || again.IsError ||
		again.StructuredContent.(map[string]any)["receipt"].(map[string]any)["status"] != "duplicate" {
		t.Fatalf("retry: %v %v", err, again)
	}
	// An unknown reason or a text field is refused before the service.
	before := r.events.batches
	for _, bad := range []map[string]any{
		{"run_id": "run-f", "client_event_id": "flag-2", "reason": "angry", "sequence": 5, "occurred_at": "2026-11-02T11:00:00Z"},
		{"run_id": "run-f", "client_event_id": "flag-3", "reason": "re_ask", "sequence": 5, "occurred_at": "2026-11-02T11:00:00Z", "text": "the person said X"},
	} {
		res, err := callTool(t, s, "knowledge_flag", bad)
		if err == nil && !res.IsError {
			t.Fatalf("flag accepted %v", bad)
		}
		if err == nil && (strings.Contains(toolText(t, res), "angry") || strings.Contains(toolText(t, res), "person said")) {
			t.Fatalf("error echoes input: %s", toolText(t, res))
		}
	}
	if r.events.batches != before {
		t.Fatal("a refused flag reached the service")
	}
}
