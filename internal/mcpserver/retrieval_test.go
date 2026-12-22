package mcpserver_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type retrievalRig struct {
	t       *testing.T
	svc     *index.Service
	ws      string
	session *mcp.ClientSession
	reindex func(sha string, files map[string]string)
}

// publicRetrieval is the production retrieval surface over svc with the
// default ranking configuration.
func publicRetrieval(svc *index.Service) mcpserver.Retrieval {
	cfg := retrieval.DefaultConfig()
	cfg.Apply(svc)
	return retrieval.NewPublic(svc, retrieval.Engine{Config: cfg})
}

var fixedNow = func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) }

func newRetrievalRig(t *testing.T, mode retrieval.Mode) *retrievalRig {
	t.Helper()
	cfg := retrieval.DefaultConfig()
	cfg.Mode = mode
	return newRetrievalRigConfig(t, cfg)
}

func newRetrievalRigConfig(t *testing.T, cfg retrieval.Config) *retrievalRig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "mcp-ret-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	svc := index.NewFixture(t, app)
	svc.Now = fixedNow
	r := &retrievalRig{t: t, svc: svc, ws: ws}
	r.reindex = func(sha string, files map[string]string) {
		root := t.TempDir()
		files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://r\n---\n# R\n"
		for name, body := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.Reindex(ctx, ws, sha, root); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Apply(svc)
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: ws, AgentID: "qe", Reader: svc.Published(),
		Retrieval: retrieval.NewPublic(svc, retrieval.Engine{Config: cfg}), Gaps: gaps.NewMemory()})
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
	r.session = session
	return r
}

func (r *retrievalRig) call(name string, args map[string]any) (map[string]any, *mcp.CallToolResult, error) {
	r.t.Helper()
	res, err := r.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError {
		return nil, res, err
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		r.t.Fatal(err)
	}
	return out, res, nil
}

func resultURIs(out map[string]any) []string {
	var uris []string
	list, _ := out["results"].([]any)
	for _, item := range list {
		uris = append(uris, item.(map[string]any)["uri"].(string))
	}
	return uris
}

func tree() map[string]string {
	return map[string]string{
		"fields.md":             "---\ntype: Note\ntitle: Movement fields\nstatus: stable\nx-akf-domain: events\n---\n\n# Schema\n\nThe `money.amount` field is decimal text.\n\n# Caveats\n\nDo not send amount as a JSON number.\n",
		"limits.md":             "---\ntype: Note\ntitle: Payment limits\nstatus: stable\nx-akf-domain: payments\n---\n\n# Limits\n\nThe retail daily limit is 10,000 AUD.\n",
		"skills/retry/SKILL.md": "---\nname: retry\ndescription: Retry a payment safely.\nlicense: Apache-2.0\n---\n\n# Procedure\n\nKeep the same idempotency key when you retry a payment.\n",
	}
}

// 34-F: search answers ranked results with the release they came from, and
// takes no revision: a pin it cannot honour is refused, not ignored.
func Test34FMCPSearchShape(t *testing.T) {
	r := newRetrievalRig(t, retrieval.ModeLexical)
	r.reindex("a1", tree())
	got, _, err := r.call("knowledge_search", map[string]any{"query": "retail daily limit", "type": "concept", "limit": 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(resultURIs(got)) == 0 || resultURIs(got)[0] != "kb://r/limits" {
		t.Fatalf("results: %v", resultURIs(got))
	}
	if got["release_sha"] != "a1" || got["ranking_version"] != retrieval.RankingVersion || got["mode"] != "lexical" || got["policy_version"] == "" {
		t.Fatalf("release fields: %v", got)
	}
	first := got["results"].([]any)[0].(map[string]any)
	for _, field := range []string{"uri", "title", "snippet", "revision", "path", "type", "trust_tier", "stale", "warnings", "sources", "rank"} {
		if _, ok := first[field]; !ok {
			t.Fatalf("result lacks %s: %v", field, first)
		}
	}
	if first["rank"].(float64) != 1 {
		t.Fatalf("rank: %v", first["rank"])
	}
	if _, has := first["section_id"]; has {
		t.Fatalf("lexical mode invented a section: %v", first)
	}
	for _, rev := range []string{"a1", "not-active"} {
		if _, res, err := r.call("knowledge_search", map[string]any{"query": "retail", "revision": rev}); err == nil && !res.IsError {
			t.Fatalf("search accepted revision %q", rev)
		}
	}
}

// 34-F: the data-access type filter, domain filter and context tool work over
// MCP, and an unsupported or unknown filter is an error and never a wider search.
func Test34FMCPFiltersAndContext(t *testing.T) {
	r := newRetrievalRig(t, retrieval.ModeSections)
	files := tree()
	files["query.md"] = "---\ntype: DataAccess\ntitle: Query payments\ndescription: How to read payment rows.\nstatus: stable\nsources:\n  - id: s\n    resource: https://github.com/acme/c/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/c.avsc\ndata_access:\n  schema_version: 1\n  id: payment-rows\n  domain: payments\n  owner: payments-platform\n  provider: kafka\n  source_ref: {connection_id: c, resource_id: payments}\n  access:\n    tool: kafka.consume\n    mode: read-only\n    auth_ref: payments-read\n    required_permissions: [topic-read]\n    parameter_schema: {type: object, properties: {id: {type: string}}, required: [id], additionalProperties: false}\n  freshness: {strategy: query-at-runtime}\n  validation: {contract_ref: c.avsc, revision: 8e6680d683ac728f0f089bd60e4a96576ab4ed45, checks: [schema-match]}\n  scope: workspace\n  classification: workspace-shareable\n  sources: [s]\n  last_reviewed: 2026-11-24\n  review_due: 2036-11-24\n---\n\n# Query\n\nQuery the pinned payment source for rows.\n"
	r.reindex("b1", files)
	out, _, err := r.call("knowledge_search", map[string]any{"query": "payment rows query", "type": "data-access"})
	if err != nil || len(resultURIs(out)) != 1 || resultURIs(out)[0] != "kb://r/query" {
		t.Fatalf("data-access filter: %v %v", out, err)
	}
	if hit := out["results"].([]any)[0].(map[string]any); hit["data_access"] == nil || hit["section_id"] == nil {
		t.Fatalf("typed contract or section missing: %v", hit)
	}
	out, _, err = r.call("knowledge_search", map[string]any{"query": "daily limit retry amount", "domain": "payments"})
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range resultURIs(out) {
		if u == "kb://r/fields" {
			t.Fatalf("the events item answered a payments query: %v", resultURIs(out))
		}
	}
	bundle, _, err := r.call("knowledge_context", map[string]any{"query": "money.amount", "token_budget": 1000})
	if err != nil || bundle["status"] != "ok" || bundle["untrusted_content"] != true {
		t.Fatalf("context: %v %v", bundle, err)
	}
	items := bundle["items"].([]any)
	if len(items) == 0 {
		t.Fatal("no context items")
	}
	for _, raw := range items {
		it := raw.(map[string]any)
		for _, field := range []string{"uri", "revision", "section_id", "citation", "text", "reason"} {
			if it[field] == nil || it[field] == "" {
				t.Fatalf("an item has no %s: %v", field, it)
			}
		}
	}
	if used := bundle["budget_used"].(float64); used > 1000 {
		t.Fatalf("budget %v", used)
	}
	none, _, err := r.call("knowledge_context", map[string]any{"query": "kubernetes pod autoscaling"})
	if err != nil || none["status"] != "no_answer" || len(none["items"].([]any)) != 0 {
		t.Fatalf("no-answer: %v %v", none, err)
	}
	// Invalid input is a tool error with a stable code and no echo.
	for _, args := range []map[string]any{
		{"query": "x1", "type": "script"}, {"query": "x1", "domain": "No Way"}, {"query": "x1", "task_kind": "run"},
		{"query": "x1", "release_session_id": "'; drop"}, {"query": "x1", "token_budget": 5},
	} {
		_, res, err := r.call("knowledge_context", args)
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("accepted %v", args)
		}
		if res != nil && strings.Contains(contentText(t, res), "drop") {
			t.Fatalf("the error echoed input: %s", contentText(t, res))
		}
	}
}

// 34-B: a session is pinned to the release that issued it. After the active
// release changes the call fails with revision_changed, the old release is not
// answered from and a restart works.
func Test34BMCPStaleSessionFailsWithRevisionChanged(t *testing.T) {
	r := newRetrievalRig(t, retrieval.ModeSections)
	r.reindex("c1", tree())
	first, _, err := r.call("knowledge_context", map[string]any{"query": "money.amount"})
	if err != nil {
		t.Fatal(err)
	}
	session := first["release_session_id"].(string)
	if _, _, err := r.call("knowledge_search", map[string]any{"query": "money.amount", "release_session_id": session}); err != nil {
		t.Fatalf("a current session was refused: %v", err)
	}
	changed := tree()
	changed["fields.md"] = strings.ReplaceAll(changed["fields.md"], "decimal text", "a string")
	r.reindex("c2", changed)
	for _, tool := range []string{"knowledge_search", "knowledge_context"} {
		_, res, err := r.call(tool, map[string]any{"query": "money.amount", "release_session_id": session})
		if err == nil && (res == nil || !res.IsError) {
			t.Fatalf("%s answered a session of an earlier release", tool)
		}
		if res != nil && !strings.Contains(contentText(t, res), "revision_changed") {
			t.Fatalf("%s: %s", tool, contentText(t, res))
		}
	}
	fresh, _, err := r.call("knowledge_context", map[string]any{"query": "money.amount"})
	if err != nil || fresh["release_sha"] != "c2" || !strings.Contains(jsonOf(fresh), "a string") {
		t.Fatalf("restart: %v %v", fresh, err)
	}
}

func jsonOf(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// 34-B: the MCP surface has no argument that names a revision, release or
// candidate to read on the context tool, and an unknown argument is refused.
func Test34BMCPContextTakesNoRevisionOrCandidate(t *testing.T) {
	r := newRetrievalRig(t, retrieval.ModeSections)
	r.reindex("d1", tree())
	for _, extra := range []map[string]any{{"revision": "d1"}, {"candidate_id": uuid.NewString()}, {"release_id": uuid.NewString()}, {"workspace_id": "other-workspace"}} {
		args := map[string]any{"query": "money.amount"}
		maps.Copy(args, extra)
		if _, res, err := r.call("knowledge_context", args); err == nil && (res == nil || !res.IsError) {
			t.Fatalf("knowledge_context accepted %v", extra)
		}
	}
	listed, err := r.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if tool.Name != "knowledge_context" {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal([]byte(jsonOf(tool.InputSchema)), &schema); err != nil {
			t.Fatal(err)
		}
		for name := range schema.Properties {
			for _, forbidden := range []string{"candidate", "revision", "release_id", "baseline"} {
				if strings.Contains(name, forbidden) {
					t.Fatalf("the context input names %q", name)
				}
			}
		}
	}
}

// ADR 0025: knowledge_context sends the standard work skill first only when
// asked, with reason standard and the same untrusted marker as every item.
func TestMCPContextIncludesStandardWorkOnRequest(t *testing.T) {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.StandardWork.URI = "kb://r/skills/standard-work"
	r := newRetrievalRigConfig(t, cfg)
	files := tree()
	files["skills/standard-work/SKILL.md"] = "---\nname: standard-work\ndescription: Rules every agent follows.\nlicense: Apache-2.0\n---\n\n# Rules\n\n- Cite the release of every answer.\n- Never print a credential.\n"
	r.reindex("s1", files)
	plain, _, err := r.call("knowledge_context", map[string]any{"query": "money.amount"})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range plain["items"].([]any) {
		if raw.(map[string]any)["reason"] == retrieval.ReasonStandard {
			t.Fatal("standard work sent without being asked for")
		}
	}
	got, _, err := r.call("knowledge_context", map[string]any{"query": "money.amount", "include_standard_work": true})
	if err != nil || got["untrusted_content"] != true || got["notice"] != retrieval.ContextNotice {
		t.Fatalf("context: %v %v", got, err)
	}
	first := got["items"].([]any)[0].(map[string]any)
	if first["reason"] != retrieval.ReasonStandard || first["uri"] != "kb://r/skills/standard-work" {
		t.Fatalf("first item: %v", first)
	}
}
