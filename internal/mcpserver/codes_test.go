package mcpserver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func stdioSession(t *testing.T, start func(context.Context, string) error) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpserver.New(mcpserver.Deps{
		WorkspaceID: "banking-demo", AgentID: "qe", Reader: fakeReader{}, Retrieval: fakeReader{},
		Gaps: gaps.NewMemory(), Start: start,
	})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func validReport(event string) map[string]any {
	return map[string]any{
		"agent_run_id": "run-1", "task_kind": "testing", "category": "stale-instruction",
		"summary": "the guide is wrong", "observed": "o", "expected": "e", "client_event_id": event,
	}
}

// Tool errors carry stable codes: a rejected report names the field and the
// reason and never the value; a malformed gap id is not found; a stored gap
// whose investigation could not be queued is named.
func TestToolErrorsCarryStableCodes(t *testing.T) {
	s := stdioSession(t, func(context.Context, string) error { return errors.New("temporal is down") })

	long := validReport("long")
	long["summary"] = strings.Repeat("Z", 501)
	res, err := callTool(t, s, "knowledge_report_gap", long)
	if err != nil || !res.IsError {
		t.Fatalf("too long: %v %v", err, res)
	}
	if text := toolText(t, res); text != "gap rejected: invalid_report field=summary reason=too_long" {
		t.Fatalf("too long text = %q", text)
	}

	bad := validReport("bad-cat")
	bad["category"] = "no-such-category"
	if res, err := callTool(t, s, "knowledge_report_gap", bad); err == nil && !res.IsError {
		t.Fatal("an unknown category was accepted")
	}

	res, err = callTool(t, s, "knowledge_report_gap", validReport("stored"))
	if err != nil || !res.IsError {
		t.Fatalf("start failure: %v %v", err, res)
	}
	text := toolText(t, res)
	id, _, _ := strings.Cut(strings.TrimPrefix(text, "investigation_unavailable: gap "), " ")
	if !strings.HasPrefix(text, "investigation_unavailable: gap ") || uuid.Validate(id) != nil || strings.Contains(text, "temporal") {
		t.Fatalf("start failure text = %q", text)
	}
	status, err := callTool(t, s, "knowledge_get_gap_status", map[string]any{"gap_id": id})
	if err != nil || status.IsError {
		t.Fatalf("the named gap is not readable: %v %v", err, status)
	}
	// A gap status carries the untrusted-content marker, as on HTTP.
	if m, _ := status.StructuredContent.(map[string]any); m["untrusted_content"] != true || m["notice"] != domain.GapNotice || m["id"] != id {
		t.Fatalf("status marker: %v", status.StructuredContent)
	}

	for _, gid := range []string{"not-a-uuid", "1", uuid.NewString() + "x"} {
		res, err := callTool(t, s, "knowledge_get_gap_status", map[string]any{"gap_id": gid})
		if err != nil || !res.IsError || toolText(t, res) != "not_found: gap not found" {
			t.Fatalf("malformed %q: %v %v", gid, err, res)
		}
	}
}

// The report tool names the allowed values in its descriptions, not as schema
// enums: the library would refuse an unlisted value before the handler and
// echo it.
func TestReportGapSchemaNamesTheEnums(t *testing.T) {
	s := stdioSession(t, nil)
	listed, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "knowledge_report_gap" {
			continue
		}
		props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
		for _, field := range []string{"category", "severity"} {
			p := props[field].(map[string]any)
			desc, _ := p["description"].(string)
			if p["enum"] != nil || !strings.Contains(desc, "high") && !strings.Contains(desc, "contradictory-sources") {
				t.Fatalf("%s schema = %v", field, p)
			}
		}
		return
	}
	t.Fatal("no report tool")
}

// An out-of-list category or severity, a wrong type or an extra field never
// comes back in the error text, on stdio and on remote MCP. A bad category or
// severity gets the same coded answer as REST.
func TestSchemaRejectionsNeverEchoInput(t *testing.T) {
	const secret = "AKIAABCDEFGHIJKLMNOP-secret-value"
	r := newRig(t, nil)
	sessions := map[string]*mcp.ClientSession{"stdio": stdioSession(t, nil), "remote": r.connect(r.token("agent-a"))}
	for name, s := range sessions {
		for field, want := range map[string]string{
			"category": "gap rejected: invalid_report field=category reason=invalid_value",
			"severity": "gap rejected: invalid_report field=severity reason=invalid_value",
		} {
			rep := validReport(name + "-" + field)
			rep[field] = secret
			res, err := callTool(t, s, "knowledge_report_gap", rep)
			// The allowed values follow: constants, never the sent value.
			if text := toolText(t, res); err != nil || !res.IsError || !strings.HasPrefix(text, want+" allowed=") || strings.Contains(text, "AKIA") {
				t.Fatalf("%s %s: %v %q", name, field, err, toolText(t, res))
			}
		}
		empty := validReport(name + "-empty-severity")
		empty["severity"] = ""
		if res, err := callTool(t, s, "knowledge_report_gap", empty); err != nil || res.IsError {
			t.Fatalf("%s: an empty severity was refused: %v %v", name, err, res)
		}
		wrongType := validReport(name + "-type")
		wrongType["summary"] = []any{secret}
		extra := validReport(name + "-extra")
		extra[secret] = secret
		for _, args := range []map[string]any{wrongType, extra} {
			res, err := callTool(t, s, "knowledge_report_gap", args)
			if err != nil || !res.IsError {
				t.Fatalf("%s: a schema violation was accepted: %v", name, err)
			}
			// The hint names a declared field or none, never a sent name or value.
			if text := toolText(t, res); strings.Contains(text, "AKIA") || !strings.HasPrefix(text, "invalid_request: the arguments do not match the tool's input schema") {
				t.Fatalf("%s: schema error text = %q", name, text)
			}
		}
	}
}

// A resource read is knowledge text: it carries the same untrusted marker as
// knowledge_get, in the content's _meta.
func TestResourceReadIsMarkedUntrusted(t *testing.T) {
	s := stdioSession(t, nil)
	res, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "kb://banking/events/movement-lifecycle"})
	if err != nil || len(res.Contents) != 1 {
		t.Fatalf("read: %v %+v", err, res)
	}
	meta := res.Contents[0].Meta
	if meta["untrusted_content"] != true || meta["notice"] != retrieval.ContextNotice || meta["revision"] != "fixture-sha" {
		t.Fatalf("meta = %v", meta)
	}
}

// knowledge_list and knowledge_list_gaps page over the real services; the
// list carries the untrusted marker and an agent lists only its own gaps.
func TestListToolsOverRealDatabase(t *testing.T) {
	d := newDBRig(t)
	d.reindex(d.wsA, "a1b2c3d", dbTree())
	a, a2 := d.connect(d.token("agent-a")), d.connect(d.token("agent-a2"))

	res, err := callTool(t, a, "knowledge_list", map[string]any{"limit": 1})
	if err != nil || res.IsError {
		t.Fatalf("list: %v %v", err, res)
	}
	text := toolText(t, res)
	if !strings.Contains(text, `"untrusted_content":true`) || !strings.Contains(text, retrieval.ContextNotice) {
		t.Fatalf("list is not marked untrusted: %s", text)
	}
	cursor := structuredString(t, res, "next_cursor")
	if cursor == "" {
		t.Fatalf("a full page has no cursor: %s", text)
	}
	next, err := callTool(t, a, "knowledge_list", map[string]any{"limit": 1, "cursor": cursor})
	if err != nil || next.IsError || toolText(t, next) == text {
		t.Fatalf("second page: %v %v", err, next)
	}

	for _, e := range []string{"g1", "g2"} {
		rep := validReport("list-" + e)
		rep["summary"] = "summary " + e
		if res, err := callTool(t, a, "knowledge_report_gap", rep); err != nil || res.IsError {
			t.Fatalf("report: %v %v", err, res)
		}
	}
	mine, err := callTool(t, a, "knowledge_list_gaps", map[string]any{"limit": 1})
	if err != nil || mine.IsError || structuredString(t, mine, "next_cursor") == "" ||
		structuredString(t, mine, "notice") != domain.GapNotice {
		t.Fatalf("list gaps: %v %v", err, mine)
	}
	others, err := callTool(t, a2, "knowledge_list_gaps", map[string]any{})
	if err != nil || others.IsError || !strings.Contains(toolText(t, others), `"gaps":[]`) {
		t.Fatalf("another actor listed gaps: %v %s", err, toolText(t, others))
	}
	bad, err := callTool(t, a, "knowledge_list_gaps", map[string]any{"cursor": "junk"})
	if err != nil || !bad.IsError || !strings.HasPrefix(toolText(t, bad), "invalid_request:") {
		t.Fatalf("bad cursor: %v %v", err, bad)
	}
}

// A shared per-actor budget (the control API's) is spent by tool calls too, so
// an actor cannot double its quota by using both surfaces.
func TestToolCallsSpendTheSharedActorBudget(t *testing.T) {
	shared := ratelimit.NewLimiter(1, nil)
	r := newRig(t, func(_ *config.MCPHTTP, o *mcpserver.RemoteOptions) { o.SharedLimit = shared })
	s := r.connect(r.token("agent-a"))
	if res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "alpha"}); err != nil || res.IsError {
		t.Fatalf("first call: %v %v", err, res)
	}
	if res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "alpha"}); err == nil && !res.IsError {
		t.Fatal("the shared budget was not spent")
	}
	// The same key the control API uses: workspace/actor.
	if _, ok := shared.Allow(wsA + "/actor-a"); ok {
		t.Fatal("the tool call did not spend from the actor's shared bucket")
	}
	if _, ok := shared.Allow(wsA + "/actor-a2"); !ok {
		t.Fatal("another actor's budget was spent")
	}
}
