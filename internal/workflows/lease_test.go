package workflows

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"
)

// A step whose lease is taken over stops, and the error it returns is the
// safe retryable one: the cancelled call's text (a URL) never reaches
// history.
func TestLostLeaseStopsTheStepWithASafeError(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "lease-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	base := uuid.NewString()
	exec := func(q string, args ...any) {
		t.Helper()
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
        VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base)
	exec(`INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
        VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base)
	exec(`UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
	g, err := gaps.NewService(app).Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "run", TaskKind: "test",
		Category: domain.CategoryMissingProcedure, Summary: "Need a procedure", Observed: "Missing", Expected: "Procedure", ClientEventID: "lease"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	store := investigation.Store{DB: app, Workspace: ws, PolicyVersion: "v1", MaxConcurrent: 1}
	if _, err := store.Enqueue(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	started, err := store.Starts(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("start %v %v", started, err)
	}
	every := leaseRenewEvery
	leaseRenewEvery = 50 * time.Millisecond
	t.Cleanup(func() { leaseRenewEvery = every })
	acts := &InvestigationActivities{Store: store, BoundWorkspace: ws}
	err = acts.executeStep(ctx, started[0], "prepare", func(ctx context.Context, _ investigation.Lease) error {
		// Another worker takes the step over.
		exec(`UPDATE operation_ledger SET lease_token=lease_token+1 WHERE workspace_id=$1 AND attempt_id=$2`, ws, started[0].AttemptID)
		select {
		case <-ctx.Done():
			return fmt.Errorf("Post \"https://model.example/v1/chat/completions\": %w", ctx.Err())
		case <-time.After(10 * time.Second):
			return errors.New("the step was not stopped")
		}
	})
	var appErr *temporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != "retryable" || strings.Contains(err.Error(), "https://") {
		t.Fatalf("lost lease error %v", err)
	}
}
