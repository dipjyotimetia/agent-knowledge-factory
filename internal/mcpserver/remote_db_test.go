package mcpserver_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// dbRig is the remote endpoint over the real index, gap service and experience
// store, connected as the non-superuser application role so row-level security
// is in force.
type dbRig struct {
	*rig
	admin, app *postgres.DB
	svc        *index.Service
	wsA, wsB   string
}

func (d *dbRig) reindex(ws, sha string, files map[string]string) {
	d.t.Helper()
	root := d.t.TempDir()
	files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://" + ws[len(ws)-6:] + "\n---\n# R\n"
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			d.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			d.t.Fatal(err)
		}
	}
	if err := d.svc.Reindex(context.Background(), ws, sha, root); err != nil {
		d.t.Fatal(err)
	}
}

func (d *dbRig) prefix(ws string) string { return "kb://" + ws[len(ws)-6:] }

func newDBRig(t *testing.T) *dbRig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	d := &dbRig{admin: admin, app: app, wsA: "mcp-a-" + uuid.NewString(), wsB: "mcp-b-" + uuid.NewString()}
	for _, ws := range []string{d.wsA, d.wsB} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
			t.Fatal(err)
		}
	}
	d.svc = index.NewFixture(t, app)
	d.svc.Now = fixedNow
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.Apply(d.svc)

	iss := fakeissuer.New(t)
	mcfg := baseConfig(iss)
	mcfg.Auth.Principals = []config.MCPPrincipal{
		{Subject: "agent-a", WorkspaceID: d.wsA, ActorID: "actor-a", Role: "agent"},
		{Subject: "agent-a2", WorkspaceID: d.wsA, ActorID: "actor-a2", Role: "agent"},
		{Subject: "agent-b", WorkspaceID: d.wsB, ActorID: "actor-b", Role: "agent"},
	}
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{
		Issuer: iss.Name, Audience: iss.Audience, JWKSURL: iss.JWKSURL(), Principals: mcfg.Auth.Principals,
		AllowInsecureHTTP: true, HTTPClient: iss.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	expCfg := config.Experience{Enabled: true, RateEventsPerMinute: 1000}
	log := slog.New(slog.DiscardHandler)
	server := mcpserver.NewRemote(mcpserver.RemoteDeps{
		Reader: d.svc.Published(), Retrieval: retrieval.NewPublic(d.svc, retrieval.Engine{Config: cfg}),
		Gaps: gaps.NewService(app), Experience: experience.NewService(app, expCfg), Logger: log,
	})
	remote, err := mcpserver.NewRemoteHandler(mcpserver.RemoteOptions{Server: server, Config: mcfg, Verifier: verifier, Ready: verifier.Ready, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", remote.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	d.rig = &rig{t: t, iss: iss, srv: srv, remote: remote, cfg: mcfg, logs: &syncBuffer{}}
	return d
}

func dbTree() map[string]string {
	return map[string]string{
		"limits.md": "---\ntype: Note\ntitle: Payment limits\nstatus: stable\n---\n\n# Limits\n\nThe retail daily limit is 10,000 AUD.\n",
		"other.md":  "---\ntype: Note\ntitle: Ledger note\nstatus: stable\n---\n\nThe ledger note says retry twice.\n",
	}
}

// 37-C: only the active release answers. A guessed SHA, a candidate id or a
// stale release session cannot select anything else, over HTTP exactly as over
// stdio.
func Test37C_ActiveRevisionOnlyOverHTTP(t *testing.T) {
	d := newDBRig(t)
	d.reindex(d.wsA, "rev-one", dbTree())
	s := d.connect(d.token("agent-a"))
	uri := d.prefix(d.wsA) + "/limits"

	got, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri})
	if err != nil || got.IsError || !strings.Contains(toolText(t, got), "10,000 AUD") {
		t.Fatalf("get: %v %v", err, got)
	}
	if got, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri, "revision": "rev-one"}); err != nil || got.IsError {
		t.Fatalf("the active revision by name: %v", err)
	}
	for _, rev := range []string{"rev-zero", "0000000000000000000000000000000000000000", "candidate:" + uuid.NewString(), "main"} {
		res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri, "revision": rev})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("revision %q was served", rev)
		}
	}
	// A release session pins one release. Changing it is revision_changed.
	first, err := callTool(t, s, "knowledge_context", map[string]any{"query": "retail daily limit"})
	if err != nil || first.IsError {
		t.Fatalf("context: %v", err)
	}
	session := structuredString(t, first, "release_session_id")
	changed := dbTree()
	changed["limits.md"] = strings.ReplaceAll(changed["limits.md"], "10,000", "12,000")
	d.reindex(d.wsA, "rev-two", changed)
	for _, tool := range []string{"knowledge_search", "knowledge_context"} {
		res, err := callTool(t, s, tool, map[string]any{"query": "retail daily limit", "release_session_id": session})
		if err != nil || !res.IsError || !strings.Contains(toolText(t, res), "revision_changed") {
			t.Fatalf("%s after a release change: %v %v", tool, err, res)
		}
	}
	fresh, err := callTool(t, s, "knowledge_context", map[string]any{"query": "retail daily limit"})
	if err != nil || fresh.IsError || !strings.Contains(toolText(t, fresh), "12,000") {
		t.Fatalf("restart: %v", err)
	}
	// The old revision, now historical, is gone from the read path.
	if res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri, "revision": "rev-one"}); err == nil && !res.IsError {
		t.Fatal("a superseded revision is still readable")
	}
}

// 37-G: two workspaces behind one endpoint. Each credential reads only its own
// workspace, by tool and by resource, and a write lands only in its own
// workspace under the credential's actor, verified in the database.
func Test37G_CrossWorkspaceIsolationOnRealDatabase(t *testing.T) {
	d := newDBRig(t)
	treeA, treeB := dbTree(), dbTree()
	treeB["limits.md"] = strings.ReplaceAll(treeB["limits.md"], "10,000", "99,999")
	d.reindex(d.wsA, "ra", treeA)
	d.reindex(d.wsB, "rb", treeB)
	a, b := d.connect(d.token("agent-a")), d.connect(d.token("agent-b"))

	for _, c := range []struct {
		s    *mcp.ClientSession
		ws   string
		want string
		not  string
	}{{a, d.wsA, "10,000", "99,999"}, {b, d.wsB, "99,999", "10,000"}} {
		res, err := callTool(t, c.s, "knowledge_get", map[string]any{"uri": d.prefix(c.ws) + "/limits"})
		if err != nil || res.IsError || !strings.Contains(toolText(t, res), c.want) || strings.Contains(toolText(t, res), c.not) {
			t.Fatalf("%s: %v %v", c.ws, err, res)
		}
		read, err := c.s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: d.prefix(c.ws) + "/limits"})
		if err != nil || !strings.Contains(read.Contents[0].Text, c.want) {
			t.Fatalf("resource %s: %v", c.ws, err)
		}
		// The other workspace's URI is not found.
		other := d.wsA
		if c.ws == d.wsA {
			other = d.wsB
		}
		if res, err := callTool(t, c.s, "knowledge_get", map[string]any{"uri": d.prefix(other) + "/limits"}); err == nil && !res.IsError {
			t.Fatalf("%s read %s", c.ws, other)
		}
		if _, err := c.s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: d.prefix(other) + "/limits"}); err == nil {
			t.Fatalf("%s read %s as a resource", c.ws, other)
		}
		srch, err := callTool(t, c.s, "knowledge_search", map[string]any{"query": "retail daily limit"})
		if err != nil || strings.Contains(toolText(t, srch), d.prefix(other)) {
			t.Fatalf("search crossed workspaces: %v", err)
		}
	}

	// Writes: persisted under the credential's workspace and actor only.
	for _, c := range []struct {
		s  *mcp.ClientSession
		id string
	}{{a, "iso-a"}, {b, "iso-b"}} {
		res, err := callTool(t, c.s, "knowledge_report_gap", map[string]any{"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction",
			"summary": "s", "observed": "o", "expected": "e", "client_event_id": c.id, "workspace_id": ""})
		if err != nil || res.IsError {
			t.Fatalf("report: %v %v", err, res)
		}
	}
	count := func(ws string) (n int, agents []string) {
		err := d.admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT agent_id FROM gap_reports WHERE workspace_id=$1`, ws)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				agents = append(agents, id)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		return len(agents), agents
	}
	if n, agents := count(d.wsA); n != 1 || agents[0] != "actor:actor-a" {
		t.Fatalf("workspace a gaps = %v", agents)
	}
	if n, agents := count(d.wsB); n != 1 || agents[0] != "actor:actor-b" {
		t.Fatalf("workspace b gaps = %v", agents)
	}
	// A gap id is opaque across workspaces.
	res, _ := callTool(t, a, "knowledge_get_gap_status", map[string]any{"gap_id": uuid.NewString()})
	if res == nil || !res.IsError {
		t.Fatal("a missing gap was reported as found")
	}
}

// 37-D: duplicates over the real services. A repeated gap report is the same
// gap. A repeated event is a duplicate receipt for the same stored event, and a
// second actor cannot append to the first actor's run.
func Test37D_DuplicateReportAndEventsOnRealDatabase(t *testing.T) {
	d := newDBRig(t)
	d.reindex(d.wsA, "ra", dbTree())
	a := d.connect(d.token("agent-a"))
	args := map[string]any{"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o",
		"expected": "e", "client_event_id": "dup-1"}
	one, err := callTool(t, a, "knowledge_report_gap", args)
	if err != nil || one.IsError {
		t.Fatalf("%v %v", err, one)
	}
	two, err := callTool(t, a, "knowledge_report_gap", args)
	if err != nil || two.IsError || structuredString(t, one, "id") != structuredString(t, two, "id") {
		t.Fatalf("a repeated report made another gap: %v", err)
	}

	now := time.Now().UTC().Add(-time.Minute)
	ev := func(id string, seq int, typ string) map[string]any {
		return map[string]any{"schema_version": 1, "client_event_id": id, "run_id": "run-mcp-1", "event_type": typ,
			"occurred_at": now.Add(time.Duration(seq) * time.Second).Format("2006-01-02T15:04:05Z"), "sequence": seq}
	}
	batch := map[string]any{"events": []any{ev("mcp-start", 0, "run.started"), ev("mcp-done", 1, "run.completed")}}
	e1, err := callTool(t, a, "experience_submit_events", batch)
	if err != nil || e1.IsError {
		t.Fatalf("events: %v %s", err, toolText(t, e1))
	}
	e2, err := callTool(t, a, "experience_submit_events", batch)
	if err != nil || e2.IsError {
		t.Fatalf("events again: %v %s", err, toolText(t, e2))
	}
	counts := func(res *mcp.CallToolResult) map[string]any {
		return res.StructuredContent.(map[string]any)["counts"].(map[string]any)
	}
	if counts(e1)["accepted"] != json.Number("2") || counts(e2)["duplicate"] != json.Number("2") {
		t.Fatalf("counts %v then %v", counts(e1), counts(e2))
	}
	receipts := func(res *mcp.CallToolResult) []string {
		var ids []string
		for _, r := range res.StructuredContent.(map[string]any)["receipts"].([]any) {
			ids = append(ids, r.(map[string]any)["receipt_id"].(string))
		}
		return ids
	}
	if strings.Join(receipts(e1), ",") != strings.Join(receipts(e2), ",") {
		t.Fatal("a repeated batch produced different receipts")
	}
	stored := func(ws string) (n int, actors map[string]bool) {
		actors = map[string]bool{}
		err := d.admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT actor_id FROM experience_events WHERE workspace_id=$1`, ws)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				n++
				actors[id] = true
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		return n, actors
	}
	if n, actors := stored(d.wsA); n != 2 || len(actors) != 1 || !actors["actor-a"] {
		t.Fatalf("stored %d events for %v", n, actors)
	}
	// Another actor in the same workspace cannot append to that run.
	a2 := d.connect(d.token("agent-a2"))
	hijack := map[string]any{"events": []any{ev("mcp-hijack", 5, "run.completed")}}
	res, err := callTool(t, a2, "experience_submit_events", hijack)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || counts(res)["accepted"] != json.Number("0") {
		t.Fatalf("a second actor wrote to another actor's run: %v", res.StructuredContent)
	}
	if n, _ := stored(d.wsA); n != 2 {
		t.Fatalf("stored %d events after a hijack attempt", n)
	}
	// Workspace b sees nothing of it.
	if n, _ := stored(d.wsB); n != 0 {
		t.Fatalf("workspace b holds %d events", n)
	}
	// knowledge_flag stores one reason-only event on the caller's own run, and
	// another actor cannot flag that run.
	flag := func(s *mcp.ClientSession, id string) *mcp.CallToolResult {
		res, err := callTool(t, s, "knowledge_flag", map[string]any{"run_id": "run-mcp-1", "client_event_id": id, "reason": "re_ask",
			"sequence": 2, "occurred_at": now.Add(2 * time.Second).Format("2006-01-02T15:04:05Z")})
		if err != nil || res.IsError {
			t.Fatalf("flag: %v %v", err, res)
		}
		return res
	}
	if st := flag(a, "mcp-flag").StructuredContent.(map[string]any)["receipt"].(map[string]any)["status"]; st != "accepted" {
		t.Fatalf("flag status = %v", st)
	}
	if st := flag(a2, "mcp-flag-hijack").StructuredContent.(map[string]any)["receipt"].(map[string]any)["status"]; st != "rejected" {
		t.Fatalf("another actor's flag status = %v", st)
	}
	var reason string
	if err := d.admin.WithWorkspace(context.Background(), d.wsA, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT flag_reason FROM experience_events WHERE workspace_id=$1 AND event_type='human.flagged' AND correction_text IS NULL`, d.wsA).Scan(&reason)
	}); err != nil || reason != "re_ask" {
		t.Fatalf("stored flag reason = %q %v", reason, err)
	}
	if n, _ := stored(d.wsA); n != 3 {
		t.Fatalf("stored %d events after a flag", n)
	}
	// A batch-level failure is a stable code with no input text.
	bad, err := callTool(t, a, "experience_submit_events", map[string]any{"events": []any{map[string]any{"schema_version": 1, "client_event_id": "x"}}})
	if err != nil || bad.IsError || counts(bad)["rejected"] != json.Number("1") {
		t.Fatalf("rejected event: %v %v", err, bad)
	}
}

// 37-A/33: over HTTP a withdrawn item is in no result, and retrieval being
// unavailable (publication control) is the same safe error as over stdio, with no database
// text.
func Test37A_WithdrawalAndUnavailableHonouredOverHTTP(t *testing.T) {
	d := newDBRig(t)
	d.reindex(d.wsA, "ra", dbTree())
	s := d.connect(d.token("agent-a"))
	uri := d.prefix(d.wsA) + "/other"
	if res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri}); err != nil || res.IsError {
		t.Fatalf("before: %v", err)
	}
	if err := d.admin.WithWorkspace(context.Background(), d.wsA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,content_digest,withdrawn_by,generation_after)
			VALUES($1,gen_random_uuid(),$2,'incident','','ops',1)`, d.wsA, uri)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": uri}); err == nil && !res.IsError {
		t.Fatal("a withdrawn item was served over HTTP")
	}
	if _, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri}); err == nil {
		t.Fatal("a withdrawn item was read as a resource over HTTP")
	}
	if res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "ledger note retry"}); err != nil || strings.Contains(toolText(t, res), uri) {
		t.Fatalf("a withdrawn item is in search: %v", err)
	}

	// Retrieval unavailable.
	if err := d.admin.WithWorkspace(context.Background(), d.wsA, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET retrieval_unavailable=true WHERE id=$1`, d.wsA)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() (*mcp.CallToolResult, error){
		"search": func() (*mcp.CallToolResult, error) {
			return callTool(t, s, "knowledge_search", map[string]any{"query": "limit"})
		},
		"context": func() (*mcp.CallToolResult, error) {
			return callTool(t, s, "knowledge_context", map[string]any{"query": "limit"})
		},
		"get": func() (*mcp.CallToolResult, error) {
			return callTool(t, s, "knowledge_get", map[string]any{"uri": d.prefix(d.wsA) + "/limits"})
		},
	} {
		res, err := call()
		if err != nil || !res.IsError || !strings.Contains(toolText(t, res), "retrieval_unavailable") {
			t.Fatalf("%s while unavailable: %v %v", name, err, res)
		}
		if strings.Contains(toolText(t, res), "SQL") || strings.Contains(toolText(t, res), "pgx") {
			t.Fatalf("%s leaked a database error", name)
		}
	}
	if _, err := s.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: d.prefix(d.wsA) + "/limits"}); err == nil || !strings.Contains(err.Error(), "retrieval") {
		t.Fatalf("resource while unavailable: %v", err)
	}
	// Workspace b is unaffected by a's state.
	d.reindex(d.wsB, "rb", dbTree())
	b := d.connect(d.token("agent-b"))
	if res, err := callTool(t, b, "knowledge_search", map[string]any{"query": "retail daily limit"}); err != nil || res.IsError {
		t.Fatalf("workspace b: %v", err)
	}
}

// 37-A: the same call returns the same answer and the same error over stdio and
// over remote HTTP, and neither shows internal text.
func Test37A_StdioAndRemoteParity(t *testing.T) {
	d := newDBRig(t)
	d.reindex(d.wsA, "ra", dbTree())
	remote := d.connect(d.token("agent-a"))

	reporter := gaps.NewService(d.app)
	rcfg := retrieval.DefaultConfig()
	rcfg.Mode = retrieval.ModeSections
	stdioServer := mcpserver.New(mcpserver.Deps{WorkspaceID: d.wsA, AgentID: "stdio", ActorID: "actor-a",
		Reader: d.svc.Published(), Retrieval: retrieval.NewPublic(d.svc, retrieval.Engine{Config: rcfg}), Gaps: reporter})
	left, right := mcp.NewInMemoryTransports()
	ss, err := stdioServer.Connect(context.Background(), left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	stdio, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdio.Close() })

	normalise := func(res *mcp.CallToolResult, err error) string {
		if err != nil {
			return "protocol-error"
		}
		raw, _ := json.Marshal(res.StructuredContent)
		return map[bool]string{true: "ERR ", false: "OK "}[res.IsError] + toolText(t, res) + string(raw)
	}
	uri := d.prefix(d.wsA) + "/limits"
	cases := map[string]map[string]any{
		"knowledge_get":        {"uri": uri},
		"knowledge_get#nf":     {"uri": d.prefix(d.wsA) + "/missing"},
		"knowledge_get#rev":    {"uri": uri, "revision": "nope"},
		"knowledge_search":     {"query": "retail daily limit"},
		"knowledge_search#bad": {"query": ""},
		"knowledge_context":    {"query": "retail daily limit"},
		"knowledge_context#rc": {"query": "retail daily limit", "release_session_id": "stale"},
		"knowledge_report_gap#invalid": {"agent_run_id": "r", "task_kind": "t", "category": "bogus-category", "summary": "s",
			"observed": "o", "expected": "e", "client_event_id": "p-1"},
		"knowledge_report_gap#secret": {"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s",
			"observed": "key AKIAABCDEFGHIJKLMNOP leaked", "expected": "e", "client_event_id": "p-2"},
		"knowledge_get_gap_status#nf":   {"gap_id": uuid.NewString()},
		"knowledge_submit_feedback#bad": {"knowledge_uri": uri, "revision": "ra", "observation": ""},
	}
	for name, args := range cases {
		tool, _, _ := strings.Cut(name, "#")
		want := normalise(callTool(t, stdio, tool, args))
		got := normalise(callTool(t, remote, tool, args))
		if want != got {
			t.Errorf("%s differs:\n stdio:  %s\n remote: %s", name, want, got)
		}
		if strings.Contains(got, "AKIAABCDEFGHIJKLMNOP") {
			t.Errorf("%s echoed a secret", name)
		}
	}
	// And a successful read has identical content.
	want := normalise(callTool(t, stdio, "knowledge_get", map[string]any{"uri": uri}))
	if !strings.HasPrefix(want, "OK ") {
		t.Fatalf("stdio baseline failed: %s", want)
	}
}

// A tag-narrowed MCP principal presents its authz tags to workspace
// transactions exactly as the HTTP API does; an untagged one presents none.
func TestRemoteMCPPresentsPrincipalAuthzTags(t *testing.T) {
	_, app := testutil.OpenMigrated(t)
	r := newRig(t, nil)
	var mu sync.Mutex
	var seen []string
	r.store.probe = func(ctx context.Context, ws string) {
		var got string
		err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT current_setting('akf.authz_tags', true)`).Scan(&got)
		})
		if err != nil {
			got = "error: " + err.Error()
		}
		mu.Lock()
		seen = append(seen, got)
		mu.Unlock()
	}
	for sub, want := range map[string]string{"tagged-a": "group:finance", "agent-a": ""} {
		mu.Lock()
		seen = nil
		mu.Unlock()
		s := r.connect(r.token(sub))
		if res, err := callTool(t, s, "knowledge_get", map[string]any{"uri": "kb://bank/a/one"}); err != nil || res.IsError {
			t.Fatalf("%s get: %v %v", sub, err, res)
		}
		mu.Lock()
		ok := len(seen) == 1 && seen[0] == want
		got := append([]string(nil), seen...)
		mu.Unlock()
		if !ok {
			t.Fatalf("%s: workspace transaction saw authz tags %q, want %q", sub, got, want)
		}
	}
}

// Search and get results are marked untrusted, as the context bundle is.
func TestRemoteMCPMarksSearchAndGetUntrusted(t *testing.T) {
	r := newRig(t, nil)
	s := r.connect(r.token("agent-a"))
	for tool, args := range map[string]map[string]any{
		"knowledge_search": {"query": "alpha"},
		"knowledge_get":    {"uri": "kb://bank/a/one"},
	} {
		res, err := callTool(t, s, tool, args)
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %v", tool, err, res)
		}
		text := toolText(t, res)
		if !strings.Contains(text, `"untrusted_content":true`) || !strings.Contains(text, retrieval.ContextNotice) {
			t.Fatalf("%s result is not marked untrusted: %s", tool, text)
		}
	}
}
