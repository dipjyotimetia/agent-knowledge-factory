package demo_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/testsuite"
)

// workflowTestTimeout is the idle timeout of the in-process Temporal test
// environments here. Their activities read and write PostgreSQL, so the SDK
// default of three seconds without an event fails under -race on a small CI
// runner even though nothing is wrong. A hung workflow still fails, after this.
const workflowTestTimeout = 2 * time.Minute

// TestBankingLearningCycle is the banking learning loop on the V2 path: two
// agents report the stale movement-event dedupe guide, one investigation
// attempt runs InvestigateGapWorkflowV2 in Temporal's test environment, the
// deterministic extractor proposes eventId from the recorded Avro contract, a
// human merges the pull request, publication promotes the merge, targeted
// retrieval improves, and an operator rollback restores the previous release.
// A reviewer edit inside the pull request is captured as review feedback; that
// part of the loop is Test29AAgenticAttemptLinksItsFeedbackAndCapturesTheHumanEdit.
func TestBankingLearningCycle(t *testing.T) {
	bankingCycle(t, true)
}

// 35-E: the gap of the banking cycle says "eventId", as the answer of the case
// that proves it does. With no recorded link the words are not matched: the
// fix is published, retrieval improves for the case, and the gap is not
// verified. The same cycle with the explicit link verifies it.
func Test35EBankingCycleNeverVerifiesAGapByItsWords(t *testing.T) {
	bankingCycle(t, false)
}

func bankingCycle(t *testing.T, link bool) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	operatorDB := testutil.OpenOperator(t)
	ws := "banking-" + uuid.NewString()
	root := repoRoot(t)
	files, evidence := bankingCorpus(t, root)
	baseSHA := strings.Repeat("f", 40)
	forge := publish.NewMemory(baseSHA, files)
	identity, _, err := forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: "Banking demo", KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	cases, err := evaluations.Load(filepath.Join(root, "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The stale baseline fails the dedupe case, and the publication gate refuses
	// a release that fails a critical case. Keep one passing case critical so
	// the gate still guards against a regression.
	for i := range cases {
		cases[i].Critical = cases[i].ID == "topic-name"
	}
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	casesPath := filepath.Join(t.TempDir(), "cases.json")
	if err = os.WriteFile(casesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	newRelease := func(db *postgres.DB) *publication.Service {
		return &publication.Service{DB: db, Index: index.New(db), Workspace: ws, Forge: forge, Identity: identity,
			CasesPath: casesPath, PolicyDigest: "fixture-policy", Sources: func(context.Context) (publication.EvidenceSet, error) { return publication.EvidenceSet(evidence), nil }}
	}
	release := newRelease(app)
	// Bootstrap the fixture tree under an explicit operator-equivalent resume.
	if err = admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = release.RequestRelease(ctx, publication.Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if _, err = release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	baseline, err := release.Baseline(ctx)
	if err != nil || baseline.SHA != baseSHA {
		t.Fatalf("bootstrap release %+v %v", baseline, err)
	}
	before, err := evaluations.RunRetrieval(ctx, cases, search(release.Index, ws))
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

	gapStore := gaps.NewService(app)
	report := domain.GapReport{
		WorkspaceID: ws, AgentRunID: "run-qe-1", TaskKind: "integration-testing",
		Category: domain.CategoryStaleInstruction, Summary: "The movement-event dedupe guide is incorrect",
		Observed:      "The authoritative event contract uses eventId for deduplication",
		Expected:      "The retrieved guide identifies a different key",
		KnowledgeRefs: []string{"kb://banking/events/movement-lifecycle"},
		EvidenceRefs:  []string{"github://dipjyotimetia/distributed-systems/contracts/avro/README.md"},
		ClientEventID: "qe-1", Severity: "medium",
	}
	first, err := gapStore.Report(ctx, report, "qe-agent")
	if err != nil {
		t.Fatal(err)
	}
	if link {
		linkRetrievalCase(t, app, ws, first.ID, "mov-dedupe-key")
	}
	report.ClientEventID = "qe-2"
	report.AgentRunID = "run-qe-2"
	second, err := gapStore.Report(ctx, report, "other-agent")
	if err != nil {
		t.Fatal(err)
	}
	canonical, linked, err := gapStore.Linked(ctx, ws, second.ID)
	if err != nil || canonical.ID != first.ID || len(linked) != 1 {
		t.Fatalf("investigation canonical=%s linked=%d err=%v", canonical.ID, len(linked), err)
	}

	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "test", MaxConcurrent: 1}
	if _, err = store.Enqueue(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	starts, err := store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %v %v", starts, err)
	}
	in := starts[0]
	// No model: the bounded curator runs the configured deterministic extractor.
	activities := &workflows.InvestigationActivities{Store: store, Agentic: &workflows.Agentic{}, Steps: workflows.Steps{
		Workspace: ws, Gaps: gapStore, DB: app, Publication: release, Publisher: forge,
		Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: evidence, Feedback: &feedback.Store{DB: app}}}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(workflowTestTimeout)
	env.RegisterWorkflow(workflows.InvestigateGapWorkflowV2)
	env.RegisterActivity(activities)
	const lifecycle = "events/movement-lifecycle.md"
	env.RegisterDelayedCallback(func() {
		// The open pull request is not published knowledge.
		mid, err := release.Index.Get(ctx, ws, "kb://banking/events/movement-lifecycle", "")
		if err != nil || !strings.Contains(mid.Body, "deduplicate by `movementId`") {
			t.Errorf("pull request was visible to default search: %v", err)
		}
		pr, err := forge.PullRequest(ctx, 1)
		if err != nil || pr.Branch != "curator/"+in.AttemptID || pr.State != "open" {
			t.Errorf("PR %+v %v", pr, err)
			return
		}
		branchFiles, err := forge.BranchFiles(ctx, pr.Branch)
		if err != nil || !strings.Contains(branchFiles[lifecycle], "deduplicate by `eventId`") {
			t.Errorf("branch: %v", err)
			return
		}
		if _, err := forge.HumanMerge(1); err != nil {
			t.Errorf("merge: %v", err)
			return
		}
		env.SignalWorkflow(workflows.SignalAttemptReview, false)
	}, time.Minute)
	env.ExecuteWorkflow(workflows.InvestigateGapWorkflowV2, workflows.InvestigationRun{Input: in})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if _, err = release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	published, err := release.Baseline(ctx)
	if err != nil || published.SHA == baseSHA {
		t.Fatalf("the merge was not published: %+v %v", published, err)
	}
	want := domain.StateVerified
	if !link {
		want = domain.StatePublished
	}
	current, err := gapStore.Status(ctx, ws, first.ID)
	if err != nil || current.State != want {
		t.Fatalf("gap state = %s, want %s (%v)", current.State, want, err)
	}
	after, err := evaluations.RunRetrieval(ctx, cases, search(release.Index, ws))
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
	events, err := gapStore.Events(ctx, ws, first.ID)
	if err != nil || len(events) < 4 {
		t.Fatalf("audit chain too short: %+v %v", events, err)
	}
	item, err := release.Index.Get(ctx, ws, "kb://banking/events/movement-lifecycle", "")
	if err != nil || !strings.Contains(item.Body, "deduplicate by `eventId`") || item.Revision != published.SHA {
		t.Fatalf("published concept = %s rev %s, want %s", item.Body, item.Revision, published.SHA)
	}
	// The merge was unchanged, so nothing was captured and no follow-up opened.
	listed, err := gapStore.List(ctx, ws)
	if err != nil || len(listed) != 2 {
		t.Fatalf("gaps after the cycle: %d %v", len(listed), err)
	}
	assertMeasuredDemoMetrics(ctx, t, app, ws, link)
	// An operator rollback restores the previous release.
	operator, err := publication.NewOperator("ops-banking")
	if err != nil {
		t.Fatal(err)
	}
	control, err := publication.NewControl(newRelease(operatorDB), operator)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = control.Rollback(ctx, publication.ControlRequest{ExpectedGeneration: &published.Generation, Reason: "bad-release", SHA: baseSHA}); err != nil {
		t.Fatal(err)
	}
	rolled, err := release.Index.Get(ctx, ws, "kb://banking/events/movement-lifecycle", "")
	if err != nil || !strings.Contains(rolled.Body, "deduplicate by `movementId`") || rolled.Revision != baseSHA {
		t.Fatalf("rollback did not restore the previous knowledge tree: rev %s %v", rolled.Revision, err)
	}
}

// bankingCorpus returns the fixture knowledge tree and the pinned evidence the
// investigation may cite. Each events page names a policy source that holds
// its own text, so the publication gate can resolve every declared source.
func bankingCorpus(t *testing.T, root string) (map[string]string, []curator.Evidence) {
	t.Helper()
	source := filepath.Join(root, "examples/banking/fixture-knowledge")
	files := map[string]string{}
	err := filepath.WalkDir(source, func(file string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(source, file)
		if err == nil {
			files[filepath.ToSlash(name)] = mustRead(t, file)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence := recordedEvidence(t)
	for name, body := range files {
		if !strings.HasPrefix(name, "events/") || strings.Contains(body, "\nsources:") {
			continue
		}
		resource := "github://fixture/sources/" + name
		files[name] = strings.Replace(body, "\n---\n", "\nsources:\n  - resource: "+resource+"\n---\n", 1)
		evidence = append(evidence, curator.Evidence{ID: resource, Location: resource, Revision: strings.Repeat("a", 40),
			Classification: "policy", Content: body})
	}
	for i := range evidence {
		evidence[i].Digest = curator.DigestOf(evidence[i].Content)
	}
	return files, evidence
}

func search(svc *index.Service, ws string) evaluations.SearchFunc {
	return func(ctx context.Context, query string) ([]evaluations.Hit, error) {
		hits, err := svc.Search(ctx, ws, query, "", 3)
		if err != nil {
			return nil, err
		}
		var out []evaluations.Hit
		for _, hit := range hits {
			item, err := svc.Get(ctx, ws, hit.URI, "")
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
