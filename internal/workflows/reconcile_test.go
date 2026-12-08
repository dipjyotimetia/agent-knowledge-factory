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
	describe := func(status enums.WorkflowExecutionStatus) *workflowservice.DescribeWorkflowExecutionResponse {
		return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: status}}
	}
	c := &mocks.Client{}
	c.On("DescribeWorkflowExecution", mock.Anything, investigation.WorkflowID(starts[0]), "").Return(describe(enums.WORKFLOW_EXECUTION_STATUS_RUNNING), nil)
	c.On("DescribeWorkflowExecution", mock.Anything, investigation.WorkflowID(starts[1]), "").Return(describe(enums.WORKFLOW_EXECUTION_STATUS_TERMINATED), nil)
	c.On("DescribeWorkflowExecution", mock.Anything, investigation.WorkflowID(starts[2]), "").Return(nil, serviceerror.NewNotFound("gone"))
	// The operator changed the curation configuration since the attempts started.
	changed := store
	changed.PolicyVersion = "v2"
	if err := (AttemptStarter{Client: c, Store: changed}).Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state := func(in investigation.Input) string {
		var s string
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state FROM investigation_attempts WHERE workspace_id=$1 AND id=$2`, ws, in.AttemptID).Scan(&s)
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := []string{state(starts[0]), state(starts[1]), state(starts[2])}; got[0] != "running" || got[1] != "cancelled" || got[2] != "failed" {
		t.Fatalf("states after reconcile = %v", got)
	}
	next, err := store.Starts(ctx)
	if err != nil || len(next) != 1 {
		t.Fatalf("freed slots were not reused: %d %v", len(next), err)
	}
}
