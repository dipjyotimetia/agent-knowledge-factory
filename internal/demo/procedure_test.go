package demo_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	runbookID   = "github://fixture/sources/event-verification-runbook.md"
	skillURI    = "kb://banking/skills/event-verification-movement-lifecycle"
	skillPath   = "skills/event-verification-movement-lifecycle/SKILL.md"
	procedureWS = "procedure-"
)

// procedureRuns reads the synthetic banking runs of the fixture.
func procedureRuns(t *testing.T) (tools []config.ProcedureTool, runs []learningtest.Run) {
	t.Helper()
	var doc struct {
		Task  string                 `json:"task_kind"`
		Tools []config.ProcedureTool `json:"tools"`
		Runs  []struct {
			ID, Actor     string
			OffsetMinutes int `json:"offset_minutes"`
			Used, Steps   []string
			Outcome       string
			Check         string
			CheckRef      string `json:"check_ref"`
		}
	}
	if err := json.Unmarshal([]byte(mustRead(t, filepath.Join(repoRoot(t), "examples/banking/experience/procedure-runs.json"))), &doc); err != nil {
		t.Fatal(err)
	}
	for _, r := range doc.Runs {
		run := learningtest.Run{ID: r.ID, Actor: r.Actor, Task: doc.Task, OffsetMinutes: r.OffsetMinutes, Used: r.Used, Outcome: r.Outcome, Check: r.Check, CheckRef: r.CheckRef}
		for _, s := range r.Steps {
			run.Steps = append(run.Steps, learningtest.Step{Tool: s})
		}
		runs = append(runs, run)
	}
	return doc.Tools, runs
}

type enqueueStarter struct{ store investigation.Store }

func (e enqueueStarter) StartInvestigation(ctx context.Context, gapID string) error {
	_, err := e.store.Enqueue(ctx, gapID)
	return err
}

type procedureFixture struct {
	t          *testing.T
	ws         string
	admin, app *postgres.DB
	forge      *recordingForge
	release    *publication.Service
	store      investigation.Store
	gapStore   *gaps.Service
	activities *workflows.InvestigationActivities
	evidence   []curator.Evidence
	files      map[string]string
	baseSHA    string
	tools      []config.ProcedureTool
	runs       []learningtest.Run
	exp        *experience.Service
	procedures *procedure.Store
	discClock  time.Time
}

func newProcedureFixture(t *testing.T) *procedureFixture {
	t.Helper()
	ctx := t.Context()
	admin, app := testutil.OpenMigrated(t)
	f := &procedureFixture{t: t, ws: procedureWS + uuid.NewString(), admin: admin, app: app, discClock: learningtest.Base.Add(7 * time.Hour)}
	f.tools, f.runs = procedureRuns(t)
	root := repoRoot(t)
	source := filepath.Join(root, "examples/banking/fixture-knowledge")
	f.files = map[string]string{}
	err := filepath.WalkDir(source, func(file string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(source, file)
		if err == nil {
			f.files[name] = mustRead(t, file)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence := recordedEvidence(t)
	// The release gate ties every concept to a source, as the agentic fixture does.
	for name, body := range f.files {
		if !strings.HasPrefix(name, "events/") || strings.Contains(body, "\nsources:") {
			continue
		}
		resource := "github://fixture/sources/" + name
		f.files[name] = strings.Replace(body, "\n---\n", "\nsources:\n  - resource: "+resource+"\n---\n", 1)
		evidence = append(evidence, curator.Evidence{ID: resource, Location: resource, Revision: strings.Repeat("a", 40),
			Digest: curator.DigestOf(body), Classification: "policy", Content: body})
	}
	runbook := mustRead(t, filepath.Join(root, "examples/banking/evidence/event-verification-runbook.md"))
	f.evidence = append(evidence, curator.Evidence{ID: runbookID, Location: runbookID, Revision: strings.Repeat("b", 40),
		Digest: curator.DigestOf(runbook), Classification: "policy", Content: runbook})
	for i := range f.evidence {
		f.evidence[i].Digest = curator.DigestOf(f.evidence[i].Content)
	}
	f.forge = &recordingForge{Memory: publish.NewMemory(strings.Repeat("f", 40), f.files)}
	identity, _, err := f.forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = admin.CreateWorkspace(ctx, postgres.Workspace{ID: f.ws, DisplayName: f.ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	cases, err := evaluations.Load(filepath.Join(root, "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range cases {
		cases[i].Critical = cases[i].Critical && cases[i].ID != "mov-dedupe-key"
	}
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	casesPath := filepath.Join(t.TempDir(), "cases.json")
	if err = os.WriteFile(casesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f.release = &publication.Service{DB: app, Index: index.New(app), Workspace: f.ws, Forge: f.forge, Identity: identity,
		CasesPath: casesPath, PolicyDigest: "fixture-policy", Sources: func(context.Context, publication.EvidenceQuery) (publication.EvidenceSet, error) {
			return publication.EvidenceSet(f.evidence), nil
		}}
	if err = admin.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, f.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.release.RequestRelease(ctx, publication.Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	f.baseSHA = strings.Repeat("f", 40)
	f.gapStore = gaps.NewService(app)
	f.store = investigation.Store{DB: app, Workspace: f.ws, PolicyVersion: "test", MaxConcurrent: 2}
	f.procedures = &procedure.Store{DB: app, Workspace: f.ws}
	agentic := &workflows.Agentic{Budget: curator.Budget{}, Procedures: procedure.Synth{Policy: procedure.NewPolicy(f.tools), Owner: "banking-demo",
		Clock: func() time.Time { return learningtest.Base.Add(7 * time.Hour) }}, ProcedureSource: f.procedures}
	f.activities = &workflows.InvestigationActivities{Store: f.store, Agentic: agentic, Steps: workflows.Steps{
		Workspace: f.ws, Gaps: f.gapStore, DB: app, Publication: f.release, Publisher: f.forge, Evidence: f.evidence, Procedures: f.procedures}}
	f.exp = experience.NewService(app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	f.exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	return f
}

func (f *procedureFixture) learningConfig() config.Learning {
	return config.Learning{DiscoveryEnabled: true, ProcedureMiningEnabled: true, ProcedureTools: f.tools}
}

// discovery builds a service as a worker process would.
func (f *procedureFixture) discovery() *discovery.Service {
	svc := discovery.New(f.app, f.ws, f.learningConfig())
	svc.Gaps, svc.Starter = f.gapStore, enqueueStarter{f.store}
	svc.Clock = func() time.Time { return f.discClock }
	procedure.Enable(svc, f.learningConfig())
	return svc
}

func (f *procedureFixture) ingest(runs ...learningtest.Run) {
	f.t.Helper()
	for _, run := range runs {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes("")})
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err = f.exp.IngestNative(context.Background(), auth.Principal{WorkspaceID: f.ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *procedureFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.app.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// learn runs one discovery pass and returns the attempt it started.
func (f *procedureFixture) learn() investigation.Input {
	f.t.Helper()
	ctx := context.Background()
	svc := f.discovery()
	for range 5 {
		res, err := svc.Scan(ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if !res.More {
			break
		}
	}
	if _, err := svc.Dispatch(ctx); err != nil {
		f.t.Fatal(err)
	}
	starts, err := f.store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		f.t.Fatalf("starts = %v %v", starts, err)
	}
	return starts[0]
}

// 30-A, 30-D, 30-E and 30-F end to end: three independently verified runs of the
// banking event-verification task become one candidate, one gap, one grounded
// skill proposal and one pull request. The skill is private until a human
// merges, the review shows support and source spans and no trace data, a
// restart changes nothing, and publication re-verifies and serves it.
func Test30AFProceduresBecomeAReviewableSkillThroughTheLoop(t *testing.T) {
	f := newProcedureFixture(t)
	ctx := t.Context()
	f.ingest(f.runs...)
	in := f.learn()
	actionable, err := f.activities.PrepareInvestigation(ctx, in)
	if err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND method='procedure' AND decision='create-skill' AND ack_required=4`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_budgets WHERE workspace_id=$1 AND model_calls=0 AND source_fetches>0`, f.ws); n != 1 {
		t.Fatal("deterministic synthesis must not call a model and must charge its source reads")
	}
	if err = f.activities.OpenInvestigation(ctx, in); err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.PullRequest(ctx, 1)
	if err != nil || pr.State != "open" {
		t.Fatalf("PR %+v %v", pr, err)
	}
	branch, err := f.forge.BranchFiles(ctx, pr.Branch)
	if err != nil {
		t.Fatal(err)
	}
	skill := branch[skillPath]
	if skill == "" || !strings.Contains(skill, "Run `validate_event_schema`") || !strings.Contains(skill, "Run `check_dedupe_key`") {
		t.Fatalf("branch skill = %q", skill)
	}
	for path := range branch {
		if strings.Contains(path, "scripts/") && path != "skills/movement-event-dedupe/scripts/noop.sh" {
			t.Fatalf("the proposal added a script: %s", path)
		}
	}
	// No raw trace data reaches Git or the review: no run, actor or check
	// reference, and no event text.
	review := f.forge.last.Title + f.forge.last.Body
	var reviewSb290 strings.Builder
	for _, body := range branch {
		reviewSb290.WriteString(body)
	}
	review += reviewSb290.String()
	for _, leak := range []string{"verify-1", "verify-2", "verify-3", "banking-qe", "ci-verify", "check-verify", f.ws} {
		if strings.Contains(review, leak) {
			t.Fatalf("the pull request carries %q", leak)
		}
	}
	for _, want := range []string{"A human must merge this", "Procedure review", "3 distinct verified runs", "0 unresolved counterexample", "correlation, not a cause", "quote sha256", "not machine-verified"} {
		if !strings.Contains(f.forge.last.Body, want) {
			t.Fatalf("review lacks %q:\n%s", want, f.forge.last.Body)
		}
	}
	// Private until a human merges.
	if main, err := f.forge.Tree(ctx, f.baseSHA); err != nil || main[skillPath] != "" {
		t.Fatalf("the default branch changed before a merge: %v", err)
	}
	hits, err := f.release.Index.Search(ctx, f.ws, "event verification movement lifecycle", "skill", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.URI == skillURI {
			t.Fatal("the candidate skill is searchable before a human merged it")
		}
	}
	// Restart: a new worker finds nothing new, and the attempt is not repeated.
	svc := f.discovery()
	if _, err = svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.Dispatch(ctx); err != nil || res.Claimed != 0 || res.Created != 0 {
		t.Fatalf("restart dispatch = %+v %v", res, err)
	}
	if n := f.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, f.ws); n != 1 {
		t.Fatalf("gaps = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, f.ws); n != 1 {
		t.Fatalf("proposals = %d", n)
	}
	if err = f.activities.OpenInvestigation(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err = f.forge.PullRequest(ctx, 2); err == nil {
		t.Fatal("a second pull request was opened")
	}
	// The merge is human. Publication re-verifies and serves the skill.
	if _, err = f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	if state, err := f.activities.CheckInvestigationReview(ctx, in, false); err != nil || state.State != "completed" {
		t.Fatalf("review %+v %v", state, err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	if hits, err = f.release.Index.Search(ctx, f.ws, "event verification movement lifecycle", "skill", 10); err != nil {
		t.Fatal(err)
	}
	served := false
	for _, hit := range hits {
		served = served || hit.URI == skillURI
	}
	if !served {
		t.Fatalf("the merged skill is not served: %+v", hits)
	}
	if _, err = svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := f.procedures.Detail(ctx, f.listedCandidate())
	if err != nil || d.Receipt == nil || d.Receipt.Status != procedure.ReceiptMerged || d.Receipt.Effectiveness != "unmeasured" {
		t.Fatalf("receipt = %+v %v", d.Receipt, err)
	}
	if gap, err := f.gapStore.Status(ctx, f.ws, in.GapID); err != nil || (gap.State != domain.StatePublished && gap.State != domain.StateVerified) {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	if err = f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error { return audit.Verify(ctx, tx, f.ws) }); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}

func (f *procedureFixture) listedCandidate() string {
	f.t.Helper()
	views, err := f.discovery().List(context.Background(), discovery.ListFilter{Kind: "procedure-opportunity"}, experience.Cursor{}, 10)
	if err != nil || len(views) != 1 {
		f.t.Fatalf("candidates = %v %v", views, err)
	}
	return views[0].ID
}

// 30-E: a reviewer who declines the pull request leaves no merge, no published
// skill and a rejected receipt.
func Test30EReviewerRejectionPublishesNoSkill(t *testing.T) {
	f := newProcedureFixture(t)
	ctx := t.Context()
	f.ingest(f.runs...)
	in := f.learn()
	if actionable, err := f.activities.PrepareInvestigation(ctx, in); err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err := f.activities.OpenInvestigation(ctx, in); err != nil {
		t.Fatal(err)
	}
	if state, err := f.activities.CheckInvestigationReview(ctx, in, true); err != nil || state.State != "completed" {
		t.Fatalf("review %+v %v", state, err)
	}
	if _, err := f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	gap, err := f.gapStore.Status(ctx, f.ws, in.GapID)
	if err != nil || gap.State != domain.StateRejected {
		t.Fatalf("gap = %+v %v", gap, err)
	}
	svc := f.discovery()
	if _, err = svc.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	d, err := f.procedures.Detail(ctx, f.listedCandidate())
	if err != nil || d.Receipt == nil || d.Receipt.Status == procedure.ReceiptMerged {
		t.Fatalf("receipt = %+v %v", d.Receipt, err)
	}
	if main, err := f.forge.Tree(ctx, f.baseSHA); err != nil || main[skillPath] != "" {
		t.Fatalf("the default branch changed: %v", err)
	}
	hits, err := f.release.Index.Search(ctx, f.ws, "event verification movement lifecycle", "skill", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.URI == skillURI {
			t.Fatal("a rejected skill is served")
		}
	}
	if n := f.count(`SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND uri=$2`, f.ws, skillURI); n != 0 {
		t.Fatalf("the rejected skill is indexed: %d", n)
	}
}

// 30-D: when the runbook does not state a step, the investigation abstains and
// opens no pull request, however often the runs succeeded.
func Test30DUnsupportedStepStopsTheLoopBeforeAnyPullRequest(t *testing.T) {
	f := newProcedureFixture(t)
	ctx := t.Context()
	// Remove the statement of the second step from every authoritative source.
	for i := range f.evidence {
		if f.evidence[i].ID == runbookID {
			f.evidence[i].Content = strings.ReplaceAll(f.evidence[i].Content, "check_dedupe_key", "the dedupe check")
			f.evidence[i].Digest = curator.DigestOf(f.evidence[i].Content)
		}
	}
	f.activities.Steps.Evidence = f.evidence
	f.ingest(f.runs...)
	in := f.learn()
	actionable, err := f.activities.PrepareInvestigation(ctx, in)
	if err != nil || actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND method='procedure' AND decision='insufficient-evidence' AND abstain_reason='no-evidence'`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if _, err = f.forge.PullRequest(ctx, 1); err == nil {
		t.Fatal("a pull request was opened for an unsupported procedure")
	}
	if n := f.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, f.ws); n != 0 {
		t.Fatalf("proposals = %d", n)
	}
	gap, err := f.gapStore.Status(ctx, f.ws, in.GapID)
	if err != nil || gap.State != domain.StateInsufficientEvidence {
		t.Fatalf("gap = %+v %v", gap, err)
	}
}
