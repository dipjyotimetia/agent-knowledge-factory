package workflows

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

// An attempt whose workflow closed without ending it (the failure record ran
// out of retries, or an operator terminated the workflow) is ended by the
// worker's reconciliation, so it stops holding a slot. A running workflow's
// attempt is left alone.
func TestReconcileEndsAttemptsWhoseWorkflowClosed(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "reconcile-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	base := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
            tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
            VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
            VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: 3}
	gapStore := gaps.NewService(app)
	for _, name := range []string{"running", "terminated", "forgotten", "waiting"} {
		g, err := gapStore.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: name, TaskKind: "test", Category: domain.CategoryMissingProcedure,
			Summary: "Need a procedure for " + name, Observed: "Documentation missing for " + name, Expected: "Procedure for " + name, ClientEventID: name}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Enqueue(ctx, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	starts, err := store.Starts(ctx)
	if err != nil || len(starts) != 3 {
		t.Fatalf("starts %d %v", len(starts), err)
	}
	for _, in := range starts {
		if err := store.Started(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	describe := func(status enums.WorkflowExecutionStatus) *client.WorkflowExecutionDescription {
		return &client.WorkflowExecutionDescription{RawResponse: &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: status}}}
	}
	// One describe fails, one workflow was terminated, and one is unknown to
	// Temporal. Reconcile handles every attempt and reports the failure.
	c := &mocks.Client{}
	c.On("DescribeWorkflow", mock.Anything, investigation.WorkflowID(starts[0]), "").Return(nil, serviceerror.NewUnavailable("down"))
	c.On("DescribeWorkflow", mock.Anything, investigation.WorkflowID(starts[1]), "").Return(describe(enums.WORKFLOW_EXECUTION_STATUS_TERMINATED), nil)
	c.On("DescribeWorkflow", mock.Anything, investigation.WorkflowID(starts[2]), "").Return(nil, serviceerror.NewNotFound("gone"))
	byID := map[string]investigation.Input{}
	for _, in := range starts {
		byID[in.AttemptID] = in
	}
	if next, err := (AttemptStarter{Client: c, Store: store}).Reconcile(ctx, ""); err == nil || next != "" {
		t.Fatal("a failed describe was not reported")
	}
	attempt := func(in investigation.Input) (string, bool) {
		var s string
		var started bool
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state,started_at IS NOT NULL FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, ws, in.AttemptID).Scan(&s, &started)
		}); err != nil {
			t.Fatal(err)
		}
		return s, started
	}
	if s, started := attempt(starts[0]); s != "running" || !started {
		t.Fatalf("an attempt whose state could not be read changed: %s %v", s, started)
	}
	if s, _ := attempt(starts[1]); s != "cancelled" {
		t.Fatalf("terminated workflow's attempt %s", s)
	}
	// Unknown to Temporal: not failed, but queued for dispatch again.
	if s, started := attempt(starts[2]); s != "running" || started {
		t.Fatalf("an attempt unknown to Temporal was %s started=%v", s, started)
	}
	next, err := store.Starts(ctx)
	if err != nil || len(next) != 2 {
		t.Fatalf("redispatch and freed slot: %d %v", len(next), err)
	}
	// The operator changed the curation configuration. A running attempt
	// pinned to the old policy that is not dispatched would hold its slot
	// forever, so it is ended.
	changed := store
	changed.PolicyVersion = "v2"
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET promoted_at=now()-interval '1 hour' WHERE workspace_id=$1`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c2 := &mocks.Client{}
	c2.On("DescribeWorkflow", mock.Anything, investigation.WorkflowID(starts[0]), "").Return(describe(enums.WORKFLOW_EXECUTION_STATUS_RUNNING), nil)
	if _, err := (AttemptStarter{Client: c2, Store: changed}).Reconcile(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s, _ := attempt(starts[2]); s != "failed" {
		t.Fatalf("a stranded old-policy attempt is %s", s)
	}
	if s, _ := attempt(starts[0]); s != "running" {
		t.Fatalf("a running workflow's attempt is %s", s)
	}
}

// Reconciliation acts only on the dispatch it observed: an attempt
// dispatched again since it was listed is not ended.
func TestReconcileLeavesARedispatchedAttempt(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "reconcile-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	base := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
            tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
            VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
            VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: 1}
	g, err := gaps.NewService(app).Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "r", TaskKind: "test", Category: domain.CategoryMissingProcedure,
		Summary: "Need a procedure", Observed: "Documentation missing", Expected: "A procedure", ClientEventID: "r"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enqueue(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	starts, err := store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %d %v", len(starts), err)
	}
	if err := store.Started(ctx, starts[0]); err != nil {
		t.Fatal(err)
	}
	listed, err := store.Live(ctx, "")
	if err != nil || len(listed) != 1 {
		t.Fatalf("live %v %v", listed, err)
	}
	// A new run was dispatched after the listing (an operator retry, or a
	// redispatch by another replica).
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET started_at=started_at+interval '1 second' WHERE workspace_id=$1 AND id=$2`, ws, starts[0].AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndDispatch(ctx, listed[0], "failed"); err != nil {
		t.Fatal(err)
	}
	if err := store.Redispatch(ctx, listed[0]); err != nil {
		t.Fatal(err)
	}
	var state string
	var started bool
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state,started_at IS NOT NULL FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, ws, starts[0].AttemptID).Scan(&state, &started)
	}); err != nil {
		t.Fatal(err)
	}
	if state != "running" || !started {
		t.Fatalf("a newer dispatch was changed: %s started=%v", state, started)
	}
	// Cleared since the listing (redispatched by another replica, or an
	// operator retry): not the same dispatch, and not an error.
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET started_at=NULL WHERE workspace_id=$1 AND id=$2`, ws, starts[0].AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndDispatch(ctx, listed[0], "failed"); err != nil {
		t.Fatalf("an undispatched attempt: %v", err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, ws, starts[0].AttemptID).Scan(&state)
	}); err != nil || state != "running" {
		t.Fatalf("an undispatched attempt was ended: %s %v", state, err)
	}
}
