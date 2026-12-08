package index_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSearchIsPublishedWorkspaceScoped(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	reset(t, "banking-demo", "other-demo")
	mustWorkspace(t, admin, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge-factory-demo-knowledge", KnowledgeRoot: root})
	mustWorkspace(t, admin, postgres.Workspace{ID: "other-demo", DisplayName: "Other", KnowledgeRepo: "other", KnowledgeRoot: otherRoot(t)})

	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, "banking-demo", "fixture-sha", root); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reindex(ctx, "other-demo", "other-sha", otherRoot(t)); err != nil {
		t.Fatal(err)
	}

	hits, err := svc.Search(ctx, "banking-demo", "dedupe movement", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected the stale dedupe guide")
	}
	foundLifecycle := false
	for _, hit := range hits {
		if strings.Contains(hit.URI, "draft-note") || strings.Contains(hit.URI, "legacy-json") {
			t.Fatalf("unapproved or superseded hit %s", hit.URI)
		}
		if strings.Contains(hit.URI, "UNIQUE_OTHER") || hit.Revision != "fixture-sha" {
			t.Fatalf("hit leaked or has wrong revision: %+v", hit)
		}
		if strings.HasSuffix(hit.URI, "/events/movement-lifecycle") {
			foundLifecycle = true
			if hit.LastReviewed == "" {
				t.Fatal("search hit omitted last_reviewed")
			}
			if !hit.Stale {
				t.Fatal("stale guide was returned without a stale warning")
			}
			if len(hit.Sources) == 0 {
				t.Fatal("provenance missing")
			}
		}
	}
	if !foundLifecycle {
		t.Fatalf("hits = %+v", hits)
	}

	draft, err := svc.Search(ctx, "banking-demo", "DRAFT_ONLY_MARKER", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(draft) != 0 {
		t.Fatalf("draft returned: %+v", draft)
	}
	other, err := svc.Search(ctx, "banking-demo", "UNIQUE_OTHER_WORKSPACE", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("cross-workspace hit: %+v", other)
	}

	item, err := svc.Get(ctx, "banking-demo", "kb://banking/events/movement-lifecycle", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(item.Body, "movementId") || item.Revision != "fixture-sha" {
		t.Fatalf("item = %+v", item)
	}
	if _, err := svc.Get(ctx, "banking-demo", "kb://banking/events/movement-lifecycle", "not-published"); err == nil {
		t.Fatal("unpublished revision was readable")
	}

	// A second SHA without the lifecycle document becomes the published view.
	trimmed := t.TempDir()
	copyFile(t, filepath.Join(root, "index.md"), filepath.Join(trimmed, "index.md"))
	if err := svc.Reindex(ctx, "banking-demo", "trimmed-sha", trimmed); err != nil {
		t.Fatal(err)
	}
	gone, err := svc.Search(ctx, "banking-demo", "deduplicate movementId", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 0 {
		t.Fatalf("deleted document still searchable: %+v", gone)
	}
	// The previous SHA is retained but is not the default read.
	if _, err := svc.Get(ctx, "banking-demo", "kb://banking/events/movement-lifecycle", ""); err == nil {
		t.Fatal("default get returned a document that is not in the published SHA")
	}
	var marked string
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT superseded_by FROM knowledge_items
			WHERE git_sha = 'fixture-sha' AND uri = 'kb://banking/events/movement-lifecycle'
		`).Scan(&marked)
	}); err != nil {
		t.Fatal(err)
	}
	if marked != "trimmed-sha" {
		t.Fatalf("previous revision superseded_by = %q", marked)
	}
	secretHits, err := svc.Search(ctx, "banking-demo", "AKIAIOSFODNN7EXAMPLE", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(secretHits) != 0 {
		t.Fatal("a secret-bearing query was executed")
	}
	var stored string
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT query_redacted FROM query_logs ORDER BY created_at DESC LIMIT 1`).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	if stored != "[redacted]" || strings.Contains(stored, "AKIA") {
		t.Fatalf("query log = %q", stored)
	}
	// Personal data in a query is replaced before the query is logged.
	if _, err := svc.Search(ctx, "banking-demo", "refund for jane.doe@example.test", "", 5); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, "banking-demo", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT query_redacted FROM query_logs ORDER BY created_at DESC LIMIT 1`).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	if stored != "refund for [redacted-email]" {
		t.Fatalf("query log = %q", stored)
	}
}

func otherRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	body := "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://other\n---\n\n# Other\n"
	if err := os.WriteFile(filepath.Join(dir, "index.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	note := "---\ntype: Note\ntitle: Other\nstatus: stable\n---\n\nUNIQUE_OTHER_WORKSPACE token.\n"
	if err := os.WriteFile(filepath.Join(dir, "note.md"), []byte(note), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFixtureAnswersSurviveRanking(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	reset(t, "rank-demo")
	mustWorkspace(t, admin, postgres.Workspace{ID: "rank-demo", DisplayName: "Rank", KnowledgeRepo: "knowledge", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, "rank-demo", "fixture-sha", root); err != nil {
		t.Fatal(err)
	}
	cases, err := evaluations.Load(filepath.Join(repoRoot(t), "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluations.RunRetrieval(ctx, cases, func(ctx context.Context, query string) ([]evaluations.Hit, error) {
		hits, err := svc.Search(ctx, "rank-demo", query, "", 10)
		if err != nil {
			return nil, err
		}
		var out []evaluations.Hit
		for _, hit := range hits {
			item, err := svc.Get(ctx, "rank-demo", hit.URI, "")
			if err != nil {
				return nil, err
			}
			out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
		}
		return out, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	hits, err := svc.Search(ctx, "rank-demo", "where to query movement events", "data-access", 5)
	if err != nil || len(hits) == 0 || hits[0].ItemType != "data-access" {
		t.Fatalf("data-access hits = %+v %v", hits, err)
	}
	want := map[string]bool{"topic-name": false, "status-values": false, "occurred-at": false, "movement-query": false}
	for _, result := range report.Results {
		if _, ok := want[result.ID]; ok {
			want[result.ID] = result.Passed
			if !result.Passed {
				t.Errorf("%s failed: %s", result.ID, result.Detail)
			}
		}
	}
}

// 25: the legacy index rollback no longer exists. Pointer changes go through
// the publication control service, which honors the persisted hold.
func Test25LegacyIndexRollbackIsRemoved(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	reset(t, "rollback-demo")
	mustWorkspace(t, admin, postgres.Workspace{ID: "rollback-demo", DisplayName: "Rollback", KnowledgeRepo: "knowledge", KnowledgeRoot: root})
	if _, ok := any(index.NewFixture(app)).(interface {
		Rollback(context.Context, string, string, string) error
	}); ok {
		t.Fatal("index.Service must not expose a direct rollback")
	}
	if err := index.New(app).Reindex(ctx, "rollback-demo", "sha-old", root); err == nil {
		t.Fatal("non-fixture index service wrote the pointer")
	}
}

func mustWorkspace(t *testing.T, admin *postgres.DB, ws postgres.Workspace) {
	t.Helper()
	if err := admin.CreateWorkspace(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
}

func analyzeIndexTables(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, "ANALYZE knowledge_items, knowledge_search_index"); err != nil {
		t.Fatal(err)
	}
}

func reset(t *testing.T, ids ...string) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tables := []string{
		"query_logs", "knowledge_search_index", "knowledge_items", "webhook_deliveries", "audit_events",
		"feedback", "evaluation_runs", "validation_runs", "evidence_links", "gap_events",
		"evaluation_cases", "proposals", "gap_retrieval_cases", "gap_evaluation_links", "gap_reports", "agent_runs", "source_snapshots",
		"source_connections",
	}
	for _, id := range ids {
		for _, table := range tables {
			if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE workspace_id = $1", id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := pool.Exec(ctx, "DELETE FROM workspaces WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSearchArmsKeepKnownHits(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	ws := "arms-" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-")
	reset(t, ws)
	mustWorkspace(t, admin, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "knowledge", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, ws, "fixture-sha", root); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		"dedupe movement", "eventId", "payment limits", "refund", "kyc", "dead letter",
		"observability", "rate limit", "schema", "avro", "ledger", "settlement",
		"oncall", "velocity", "withdrawal", "account state", "movement lifecycle",
		"retry", "skill", "index",
	}
	for _, query := range queries {
		hits, err := svc.Search(ctx, ws, query, "", 5)
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if hits == nil {
			t.Fatalf("%s returned nil", query)
		}
	}
	hits, err := svc.Search(ctx, ws, "dedupe movement", "", 3)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, hit := range hits {
		if strings.Contains(hit.URI, "movement-lifecycle") || strings.Contains(hit.URI, "movement-event-dedupe") {
			found = true
		}
	}
	if !found {
		t.Fatalf("top hits = %+v", hits)
	}
}

// The lexical search applies the read scope inside its candidate arms: the
// match operators read the searched revision only, not every retained release.
// The app role cannot use a GIN index for those operators (ADR 0018), so this
// is what bounds the work.
func TestLexicalSearchReadsOnlyTheSearchedRevision(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	const ws = "lexical-scope"
	reset(t, ws)
	bundle := func(n int) string {
		dir := t.TempDir()
		body := "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://scope\n---\n\n# Scope\n"
		if err := os.WriteFile(filepath.Join(dir, "index.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			note := fmt.Sprintf("---\ntype: Note\ntitle: Note %d\nstatus: stable\n---\n\nraretoken_x body %d.\n", i, i)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("n%d.md", i)), []byte(note), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	old, current := bundle(200), bundle(2)
	mustWorkspace(t, admin, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "k", KnowledgeRoot: current})
	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, ws, "old-sha", old); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reindex(ctx, ws, "new-sha", current); err != nil {
		t.Fatal(err)
	}
	hits, err := svc.Search(ctx, ws, "raretoken_x", "", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("hits=%+v err=%v", hits, err)
	}
	// The suite shares one database. Statistics gathered before this
	// workspace's rows existed estimate it at about one row, so every index
	// on workspace_id costs the same and the planner may pick one that cannot
	// bound the revision. A deployment's statistics include its workspace
	// (autovacuum analyzes after a release is indexed), so analyze here to
	// ask the same question of the query it will see.
	analyzeIndexTables(t)
	var plan []byte
	if err := app.WithWorkspaceRead(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		// A table this small is cheaper to scan whole. Turning sequential
		// scans off asks whether a revision predicate can bound each arm.
		if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+index.LexicalSearchSQL(),
			ws, "published", "", "", "", true, "", "raretoken_x", 30, []string{`%raretoken\_x%`}, time.Now(), "").Scan(&plan)
	}); err != nil {
		t.Fatal(err)
	}
	var nodes []any
	if err := json.Unmarshal(plan, &nodes); err != nil {
		t.Fatal(err)
	}
	// Every scan that applies a match operator (@@, % or ILIKE) examines at
	// most the searched revision's rows: those it returned plus those its
	// filter removed.
	var most float64
	arms := 0
	var walk func(v any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			filter, _ := n["Filter"].(string)
			if rel, _ := n["Relation Name"].(string); (rel == "knowledge_items" || rel == "knowledge_search_index") &&
				(strings.Contains(filter, "@@") || strings.Contains(filter, " % ") || strings.Contains(filter, "~~*")) {
				arms++
				rows, _ := n["Actual Rows"].(float64)
				removed, _ := n["Rows Removed by Filter"].(float64)
				loops, _ := n["Actual Loops"].(float64)
				most = max(most, (rows+removed)*max(loops, 1))
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, child := range n {
				walk(child)
			}
		}
	}
	walk(nodes)
	if arms == 0 || most > 10 {
		t.Fatalf("%d match scans, one examined %v rows; the searched revision has 2 items:\n%s", arms, most, plan)
	}
}

// An identifier is matched literally in a section read: "_" and "%" in it are
// not LIKE wildcards.
func TestSectionIdentifierIsMatchedLiterally(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	const ws = "section-ident"
	reset(t, ws)
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.md", "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://ident\n---\n\n# Ident\n")
	write("exact.md", "---\ntype: Note\ntitle: Exact\nstatus: stable\n---\n\nThe field is acct_id here.\n")
	write("near.md", "---\ntype: Note\ntitle: Near\nstatus: stable\n---\n\nThe field is acctXid here.\n")
	mustWorkspace(t, admin, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "k", KnowledgeRoot: dir})
	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, ws, "ident-sha", dir); err != nil {
		t.Fatal(err)
	}
	pool, err := svc.Published().SectionPool(ctx, ws, "", index.SectionQuery{Text: "acct_id", Tsquery: "zzzznomatch", Idents: []string{"acct_id"}, Pool: 10})
	if err != nil {
		t.Fatal(err)
	}
	var uris []string
	for _, h := range pool.Hits {
		uris = append(uris, h.URI)
	}
	if len(uris) != 1 || uris[0] != "kb://ident/exact" {
		t.Fatalf("sections matched %v, want only kb://ident/exact", uris)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	body, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, body, 0o644); err != nil {
		t.Fatal(err)
	}
}
