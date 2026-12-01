package demo_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/testsuite"
)

func TestBankingLearningCycle(t *testing.T) {
	bankingCycle(t, true)
}

// 35-E: the gap of the banking cycle says "eventId", as the answer of the case
// that proves it does. With no recorded link the words are not matched: the
// fix is published, retrieval improves for the case, and the gap is not
// verified. The same cycle with the explicit link verifies it.
func Test35ELegacyPathNeverVerifiesAGapByItsWords(t *testing.T) {
	bankingCycle(t, false)
}

func bankingCycle(t *testing.T, link bool) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	reset(t, "banking-demo")
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	cases, err := evaluations.Load(filepath.Join(repoRoot(t), "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{
		ID: "banking-demo", DisplayName: "Banking demo", KnowledgeRepo: "knowledge-factory-demo-knowledge", KnowledgeRoot: root,
	}); err != nil {
		t.Fatal(err)
	}
	idx := index.NewFixture(app)
	if err := idx.Reindex(ctx, "banking-demo", "fixture-sha", root); err != nil {
		t.Fatal(err)
	}
	before, err := evaluations.RunRetrieval(ctx, cases, search(idx))
	if err != nil {
		t.Fatal(err)
	}
	if find(t, before, "mov-dedupe-key").Passed {
		t.Fatal("baseline already retrieved eventId")
	}
	passedBefore := map[string]bool{}
	for _, result := range before.Results {
		if result.Critical && result.Passed {
			passedBefore[result.ID] = true
		}
	}

	store := gaps.NewService(app)
	report := domain.GapReport{
		WorkspaceID: "banking-demo", AgentRunID: "run-qe-1", TaskKind: "integration-testing",
		Category: domain.CategoryStaleInstruction, Summary: "The movement-event dedupe guide is incorrect",
		Observed:      "The authoritative event contract uses eventId for deduplication",
		Expected:      "The retrieved guide identifies a different key",
		KnowledgeRefs: []string{"kb://banking/events/movement-lifecycle"},
		EvidenceRefs:  []string{"github://dipjyotimetia/distributed-systems/contracts/avro/README.md"},
		ClientEventID: "qe-1", Severity: "medium",
	}
	first, err := store.Report(ctx, report, "qe-agent")
	if err != nil {
		t.Fatal(err)
	}
	if link {
		linkRetrievalCase(t, app, "banking-demo", first.ID, "mov-dedupe-key")
	}
	report.ClientEventID = "qe-2"
	report.AgentRunID = "run-qe-2"
	second, err := store.Report(ctx, report, "other-agent")
	if err != nil {
		t.Fatal(err)
	}
	canonical, linked, err := store.Linked(ctx, "banking-demo", second.ID)
	if err != nil || canonical.ID != first.ID || len(linked) != 1 {
		t.Fatalf("investigation canonical=%s linked=%d err=%v", canonical.ID, len(linked), err)
	}

	repo := publish.NewMemory("fixture-sha", map[string]string{"placeholder": "x"})
	steps := &workflows.Steps{
		Workspace: "banking-demo", KnowledgeRoot: root, Gaps: store, DB: app, Index: idx,
		Publisher: repo, Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: recordedEvidence(t),
		CasesPath: filepath.Join(repoRoot(t), "examples/banking/tests/cases.json"),
		Feedback:  &feedback.Store{DB: app},
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(steps)
	env.RegisterDelayedCallback(func() {
		mid, err := idx.Get(ctx, "banking-demo", "kb://banking/skills/movement-event-dedupe", "")
		if err != nil || !strings.Contains(mid.Body, "deduplicate by `movementId`") {
			t.Errorf("pull request was visible to default search: %v", err)
		}
		branchFiles, err := repo.BranchFiles(ctx, "curator/"+first.ID)
		if err != nil {
			t.Errorf("branch: %v", err)
			return
		}
		const skillPath = "skills/movement-event-dedupe/SKILL.md"
		if err := repo.Revise(1, skillPath, branchFiles[skillPath]+"\nREVIEWED_SENTENCE\n"); err != nil {
			t.Errorf("revise: %v", err)
			return
		}
		merged, err := repo.HumanMerge(1)
		if err != nil {
			t.Errorf("merge: %v", err)
			return
		}
		env.SignalWorkflow(workflows.SignalReview, workflows.ReviewSignal{Merged: true, MergeSHA: merged})
	}, time.Second)
	env.ExecuteWorkflow(workflows.TriageGapWorkflow, workflows.Input{GapID: first.ID}) //nolint:staticcheck // V1 replay fixture
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	var result workflows.Result
	if err := env.GetWorkflowResult(&result); err != nil {
		t.Fatal(err)
	}
	want := domain.StateVerified
	if !link {
		want = domain.StatePublished
	}
	if !result.Published || result.State != want {
		t.Fatalf("workflow result = %+v, want state %s", result, want)
	}
	after, err := evaluations.RunRetrieval(ctx, cases, search(idx))
	if err != nil {
		t.Fatal(err)
	}
	if !find(t, after, "mov-dedupe-key").Passed {
		t.Fatalf("dedupe did not improve: %+v", find(t, after, "mov-dedupe-key"))
	}
	for _, result := range after.Results {
		if passedBefore[result.ID] && !result.Passed {
			t.Fatalf("critical regression on %s", result.ID)
		}
	}
	events, err := store.Events(ctx, "banking-demo", first.ID)
	if err != nil || len(events) < 4 {
		t.Fatalf("audit chain too short: %+v %v", events, err)
	}
	item, err := idx.Get(ctx, "banking-demo", "kb://banking/events/movement-lifecycle", "")
	if err != nil || !strings.Contains(item.Body, "deduplicate by `eventId`") || item.Revision != result.Revision {
		t.Fatalf("published concept = %s rev %s", item.Body, item.Revision)
	}
	// KF-29 intentionally replaces the old behaviour, which turned every added
	// reviewer line into a follow-up gap. The human edit is captured as a semantic
	// diff and stored as unclassified-for-learning review feedback with unknown
	// attribution. It does not open a gap by itself: a follow-up needs a
	// reviewer classification and the shared discovery thresholds.
	listed, err := store.List(ctx, "banking-demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, gap := range listed {
		if strings.Contains(gap.Report.Expected, "REVIEWED_SENTENCE") {
			t.Fatal("a human edit opened a follow-up gap without classification")
		}
	}
	captured := feedbackFor(ctx, t, app, "banking-demo", "REVIEWED_SENTENCE")
	if captured.Channel != "pr-diff" || captured.ActorID != "unknown" || captured.Class.Kind != "review-comment" || captured.Class.Scope != "task" {
		t.Fatalf("captured review feedback = %+v", captured)
	}
	assertMeasuredDemoMetrics(ctx, t, app, link)
	if err := idx.Reindex(ctx, "banking-demo", "rolled-back", root); err != nil {
		t.Fatal(err)
	}
	rolled, err := idx.Get(ctx, "banking-demo", "kb://banking/skills/movement-event-dedupe", "")
	if err != nil || !strings.Contains(rolled.Body, "deduplicate by `movementId`") {
		t.Fatal("rollback did not restore the previous knowledge tree")
	}
}

func search(svc *index.Service) evaluations.SearchFunc {
	return func(ctx context.Context, query string) ([]evaluations.Hit, error) {
		hits, err := svc.Search(ctx, "banking-demo", query, "", 3)
		if err != nil {
			return nil, err
		}
		var out []evaluations.Hit
		for _, hit := range hits {
			item, err := svc.Get(ctx, "banking-demo", hit.URI, "")
			if err != nil {
				return nil, err
			}
			out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
		}
		return out, nil
	}
}

func recordedEvidence(t *testing.T) []curator.Evidence {
	t.Helper()
	root := repoRoot(t)
	return []curator.Evidence{
		{ID: "readme", Location: "github://dipjyotimetia/distributed-systems/contracts/avro/README.md", Revision: "8e6680d683ac728f0f089bd60e4a96576ab4ed45", Digest: "sha256:readme", Classification: "contract", Content: mustRead(t, filepath.Join(root, "internal/ingestion/github/testdata/readme.md"))},
		{ID: "schema", Location: "github://dipjyotimetia/distributed-systems/contracts/avro/movement-lifecycle-event.avsc", Revision: "8e6680d683ac728f0f089bd60e4a96576ab4ed45", Digest: "sha256:schema", Classification: "contract", Content: mustRead(t, filepath.Join(root, "internal/ingestion/github/testdata/movement-lifecycle-event.avsc"))},
	}
}

func find(t *testing.T, report evaluations.Report, id string) evaluations.Result {
	t.Helper()
	for _, result := range report.Results {
		if result.ID == id {
			return result
		}
	}
	t.Fatalf("missing %s", id)
	return evaluations.Result{}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod")
		}
		dir = parent
	}
}

func reset(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, table := range []string{
		"query_logs", "knowledge_search_index", "knowledge_items", "webhook_deliveries", "audit_events",
		"feedback", "evidence_links", "gap_events", "validation_runs", "evaluation_runs",
		"evaluation_cases", "proposals", "gap_retrieval_cases", "gap_evaluation_links", "gap_reports", "agent_runs", "source_snapshots",
		"source_connections", "workspaces",
	} {
		query := "DELETE FROM " + table + " WHERE workspace_id = $1"
		if table == "workspaces" {
			query = "DELETE FROM workspaces WHERE id = $1"
		}
		if _, err := pool.Exec(ctx, query, id); err != nil {
			t.Fatal(err)
		}
	}
}

// feedbackFor returns the one feedback whose text contains needle.
func feedbackFor(ctx context.Context, t *testing.T, db *postgres.DB, workspace, needle string) feedback.Record {
	t.Helper()
	records, err := feedback.Store{DB: db}.List(ctx, workspace, feedback.Filter{}, experience.Cursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var found []feedback.Record
	for _, r := range records {
		if strings.Contains(r.Observation, needle) {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("feedback containing %q: %d of %d", needle, len(found), len(records))
	}
	return found[0]
}
