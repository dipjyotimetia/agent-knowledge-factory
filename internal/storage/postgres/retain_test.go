package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestRetentionBatchesAndLeavesLiveRows(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "retain-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge", RetentionDays: 1}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO trace_records(workspace_id,id,owner_actor,agent_run_id,schema_version,content_digest,sanitised_payload,created_at,expires_at)
			SELECT $1, gen_random_uuid(), 'agent-a', 'run', 1, repeat('ab', 32), '{}'::jsonb, now() - interval '3 days', now() - interval '1 day'
			FROM generate_series(1, 2500)`, ws); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO trace_records(workspace_id,id,owner_actor,agent_run_id,schema_version,content_digest,sanitised_payload,created_at,expires_at)
			VALUES ($1, $2, 'agent-a', 'live', 1, repeat('cd', 32), '{}'::jsonb, now(), now() + interval '1 day')`, ws, uuid.NewString()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,tree_digest,expires_at)
			SELECT $1, gen_random_uuid(), repeat('a', 64), now() - interval '1 day' FROM generate_series(1, 3)`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	beats := 0
	done := make(chan error, 1)
	go func() {
		done <- app.EnforceRetention(ctx, ws, postgres.RetentionOptions{BatchSize: 1000, Heartbeat: func() { beats++ }})
	}()
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	err := admin.WithWorkspace(lockCtx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, ws)
		return err
	})
	cancel()
	if err != nil {
		t.Fatalf("workspace lock waited on retention: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if beats < 3 {
		t.Fatalf("heartbeats = %d", beats)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var expired, live, candidates int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM trace_records WHERE workspace_id=$1 AND expires_at<=now()`, ws).Scan(&expired); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM trace_records WHERE workspace_id=$1 AND agent_run_id='live'`, ws).Scan(&live); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM publication_candidates WHERE workspace_id=$1`, ws).Scan(&candidates); err != nil {
			return err
		}
		if expired != 0 || live != 1 || candidates != 0 {
			t.Fatalf("expired=%d live=%d candidates=%d", expired, live, candidates)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
