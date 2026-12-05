package investigation

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Attempts waiting in review must not count against the concurrency limit, or
// unreviewed pull requests starve new work.
func TestStartsCountsOnlyRunningAttemptsAgainstTheLimit(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "queue-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	store := Store{DB: app, Workspace: ws, PolicyVersion: "test", MaxConcurrent: 1}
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
	gapStore := gaps.NewService(app)
	for _, item := range []string{"alpha", "beta"} {
		g, err := gapStore.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: item, TaskKind: "test", Category: domain.CategoryMissingProcedure,
			Summary: "Need a procedure for " + item, Observed: "Documentation missing for " + item, Expected: "Procedure for " + item,
			ClientEventID: item}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Enqueue(ctx, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	running := func() int {
		var n int
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND state='running'`, ws).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	first, err := store.Starts(ctx)
	if err != nil || len(first) != 1 {
		t.Fatalf("first start %d %v", len(first), err)
	}
	if _, err := store.Starts(ctx); err != nil || running() != 1 {
		t.Fatalf("a running attempt holds the only slot: %d %v", running(), err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='review',review_at=now() WHERE workspace_id=$1 AND id=$2`, ws, first[0].AttemptID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Starts(ctx); err != nil || running() != 1 {
		t.Fatalf("an attempt in review must free its slot: running=%d %v", running(), err)
	}
}
