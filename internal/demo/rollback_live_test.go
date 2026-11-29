package demo_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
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
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

// 25-A and 25-F against a live Temporal server and PostgreSQL: a rollback and
// the resulting hold survive a worker restart, held workspaces start no
// investigation, and an operator resume under a reviewed remediation lets the
// queued attempt dispatch again.
func Test25LiveRollbackSurvivesWorkerRestartAndResume(t *testing.T) {
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("TEMPORAL_ADDRESS is unset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, app := testutil.OpenMigrated(t)
	operatorDB := testutil.OpenOperator(t)
	ws := "rollback-" + uuid.NewString()
	files := map[string]string{"index.md": "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://release\n---\n# Release\n"}
	for _, name := range []string{"alpha.md", "beta.md"} {
		files[name] = "---\ntype: Note\ntitle: Pipeline protocol\nstatus: stable\nsources:\n  - resource: github://fixture/sources/policy.md\n---\n\nThe pipeline protocol marker is `teal`.\n"
	}
	forge := publish.NewMemory(strings.Repeat("a", 40), files)
	identity, _, err := forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	suite := make([]evaluations.Case, 20)
	for i := range suite {
		suite[i] = evaluations.Case{ID: uuid.NewString(), Kind: "documentation-gap", RetrievalQuery: "pipeline protocol", Answer: "protocol", Extract: "contains", Critical: true}
	}
	raw, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	cases := filepath.Join(t.TempDir(), "cases.json")
	if err = os.WriteFile(cases, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := publication.EvidenceSet{{ID: "policy", Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40),
		Digest: "test-digest", Classification: "policy", Content: "The pipeline protocol marker is `blue`."}}
	newService := func(db *postgres.DB) *publication.Service {
		return &publication.Service{DB: db, Index: index.New(db), Forge: forge, Workspace: ws, Identity: identity, CasesPath: cases,
			PolicyDigest: "fixture-policy", Sources: func(context.Context) (publication.EvidenceSet, error) { return evidence, nil }}
	}
	release := newService(app)
	// Bootstrap A under an explicit operator-equivalent resume of the fixture.
	if err = admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	process := func(svc *publication.Service) error {
		if _, err := svc.RequestRelease(ctx, publication.Request{Trigger: "operator"}); err != nil {
			return err
		}
		for {
			done, err := svc.Process(ctx)
			if !done {
				return nil
			}
			if err != nil && !errors.Is(err, publication.ErrHeld) && !errors.Is(err, publication.ErrRejected) {
				return err
			}
		}
	}
	if err = process(release); err != nil {
		t.Fatal(err)
	}
	baseA, err := release.Baseline(ctx)
	if err != nil || baseA.ReleaseID == "" {
		t.Fatalf("release A %+v %v", baseA, err)
	}
	updated := forge.Files()
	updated["alpha.md"] = strings.ReplaceAll(updated["alpha.md"], "`teal`", "`blue`")
	forge.HumanCommit(updated)
	if err = process(release); err != nil {
		t.Fatal(err)
	}
	baseB, err := release.Baseline(ctx)
	if err != nil || baseB.SHA == baseA.SHA {
		t.Fatalf("release B %+v %v", baseB, err)
	}
	operator, err := publication.NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	control, err := publication.NewControl(newService(operatorDB), operator)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = control.Rollback(ctx, publication.ControlRequest{ExpectedGeneration: &baseB.Generation, Reason: "bad-release", SHA: baseA.SHA, QuarantinePrevious: true}); err != nil {
		t.Fatal(err)
	}
	rolled, err := release.Baseline(ctx)
	if err != nil || rolled.SHA != baseA.SHA || !rolled.Held {
		t.Fatalf("rolled back %+v %v", rolled, err)
	}

	// An investigation is queued while the workspace is held.
	gapStore := gaps.NewService(app)
	gap, err := gapStore.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "run", TaskKind: "integration-testing",
		Category: domain.CategoryMissingProcedure, Summary: "A procedure is undocumented", Observed: "a", Expected: "b", ClientEventID: "live-25"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(client.Options{HostPort: address})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "test", MaxConcurrent: 1}
	starter := workflows.AttemptStarter{Client: c, Store: store, Queue: workflows.AttemptQueue("kf25", ws)}
	attempt, err := store.Enqueue(ctx, gap.ID)
	if err != nil {
		t.Fatal(err)
	}
	startWorker := func(svc *publication.Service) worker.Worker {
		activities := &workflows.InvestigationActivities{Store: store, Starter: starter, Steps: workflows.Steps{
			Workspace: ws, Gaps: gapStore, DB: app, Index: svc.Index, Publication: svc, Publisher: forge,
			Rules: []curator.Rule{curator.BankingDedupeRule()}, Evidence: []curator.Evidence(evidence)}}
		w := worker.New(c, starter.Queue, worker.Options{})
		w.RegisterWorkflow(workflows.InvestigateGapWorkflowV2)
		w.RegisterWorkflow(workflows.DrainInvestigationsWorkflowV2)
		w.RegisterActivity(activities)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		return w
	}
	drain := func() {
		t.Helper()
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: starter.Queue}, workflows.DrainInvestigationsWorkflowV2,
			workflows.DrainInvestigationsInput{WorkspaceID: ws})
		if err != nil {
			t.Fatal(err)
		}
		if err = run.Get(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	attemptState := func() string {
		t.Helper()
		var state string
		if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state FROM investigation_attempts WHERE id=$1`, attempt.AttemptID).Scan(&state)
		}); err != nil {
			t.Fatal(err)
		}
		return state
	}
	workflowStarted := func() bool {
		t.Helper()
		_, err := c.DescribeWorkflow(ctx, investigation.WorkflowID(attempt), "")
		var missing *serviceerror.NotFound
		if errors.As(err, &missing) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return true
	}
	first := startWorker(release)
	drain()
	first.Stop()
	if attemptState() != "queued" || workflowStarted() {
		t.Fatalf("a held workspace started an investigation: state %s", attemptState())
	}

	// Restart: a new worker process, a new connection pool, nothing in memory.
	restartedDB, err := postgres.Open(ctx, testutil.AppDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer restartedDB.Close()
	restarted := newService(restartedDB)
	second := startWorker(restarted)
	defer second.Stop()
	forge.HumanCommit(updated) // Git head advances with the quarantined content again.
	if err = process(restarted); err != nil {
		t.Fatal(err)
	}
	drain()
	if after, err := restarted.Baseline(ctx); err != nil || after != rolled {
		t.Fatalf("the restarted worker moved the pointer: %+v %v", after, err)
	}
	if attemptState() != "queued" || workflowStarted() {
		t.Fatal("investigation started after restart while held")
	}
	if _, err := control.Resume(ctx, publication.ControlRequest{ExpectedGeneration: &rolled.Generation, Reason: "remediation-reviewed"}); !errors.Is(err, publication.ErrResumeRejected) {
		t.Fatalf("resume with quarantined content in the head: %v", err)
	}

	// A reviewed remediation removes the invalid content and may resume.
	fixed := forge.Files()
	fixed["alpha.md"] = strings.ReplaceAll(fixed["alpha.md"], "`blue`", "`teal`")
	fixed["beta.md"] = strings.ReplaceAll(fixed["beta.md"], "`teal`", "`blue`")
	remediation := forge.HumanCommit(fixed)
	res, err := control.Resume(ctx, publication.ControlRequest{ExpectedGeneration: &rolled.Generation, Reason: "remediation-reviewed"})
	if err != nil || res.OperationID == "" {
		t.Fatalf("resume %+v %v", res, err)
	}
	if err = process(restarted); err != nil {
		t.Fatal(err)
	}
	final, err := restarted.Baseline(ctx)
	if err != nil || final.SHA != remediation || final.Held {
		t.Fatalf("final %+v %v", final, err)
	}
	drain()
	if attemptState() == "queued" || !workflowStarted() {
		t.Fatalf("the queued investigation did not dispatch after resume (state %s)", attemptState())
	}
	_ = c.TerminateWorkflow(ctx, investigation.WorkflowID(attempt), "", "test cleanup")
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return audit.Verify(ctx, tx, ws)
	}); err != nil {
		t.Fatal(err)
	}
}
