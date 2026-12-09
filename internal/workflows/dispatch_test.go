package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

// One attempt whose start fails does not block the attempts after it: they
// are started and marked, and the failure is reported.
func TestDispatchContinuesPastAFailedStart(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "dispatch-" + uuid.NewString()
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
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: 2}
	gapStore := gaps.NewService(app)
	for _, name := range []string{"first", "second"} {
		g, err := gapStore.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: name, TaskKind: "test", Category: domain.CategoryMissingProcedure,
			Summary: "Need a procedure for " + name, Observed: "Documentation missing for " + name, Expected: "Procedure for " + name, ClientEventID: name}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Enqueue(ctx, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := store.Starts(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("starts %d %v", len(pending), err)
	}
	failing := investigation.WorkflowID(pending[0])
	c := &mocks.Client{}
	c.On("ExecuteWorkflow", mock.Anything, mock.MatchedBy(func(o client.StartWorkflowOptions) bool { return o.ID == failing }), mock.Anything, mock.Anything).
		Return(nil, serviceerror.NewUnavailable("down"))
	c.On("ExecuteWorkflow", mock.Anything, mock.MatchedBy(func(o client.StartWorkflowOptions) bool { return o.ID != failing }), mock.Anything, mock.Anything).
		Return(&mocks.WorkflowRun{}, nil)
	err = AttemptStarter{Client: c, Store: store, Queue: "q"}.Dispatch(ctx)
	if unavailable := (*serviceerror.Unavailable)(nil); !errors.As(err, &unavailable) {
		t.Fatalf("dispatch error %v", err)
	}
	left, err := store.Starts(ctx)
	if err != nil || len(left) != 1 || left[0].AttemptID != pending[0].AttemptID {
		t.Fatalf("left %+v %v", left, err)
	}
}
