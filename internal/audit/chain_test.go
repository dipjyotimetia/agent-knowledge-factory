package audit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAuditHashChain(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "audit-demo", DisplayName: "Audit", KnowledgeRepo: "k"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool, err := pgxpool.New(context.Background(), testutil.AdminDSN())
		if err != nil {
			return
		}
		defer pool.Close()
		_, _ = pool.Exec(context.Background(), "DELETE FROM audit_events WHERE workspace_id = 'audit-demo'")
		_, _ = pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = 'audit-demo'")
	})
	err := app.WithWorkspace(ctx, "audit-demo", func(ctx context.Context, tx pgx.Tx) error {
		if _, err := audit.Append(ctx, tx, "audit-demo", audit.Event{
			Actor: "curator", Action: "propose", ObjectType: "gap", ObjectID: "g1", Details: map[string]any{"redacted": true},
		}); err != nil {
			return err
		}
		_, err := audit.Append(ctx, tx, "audit-demo", audit.Event{
			Actor: "reviewer", Action: "merge", ObjectType: "proposal", ObjectID: "p1", Details: map[string]any{"sha": "abc"},
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, "audit-demo", func(ctx context.Context, tx pgx.Tx) error {
		return audit.Verify(ctx, tx, "audit-demo")
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditEventsAreImmutableAndGapsBreakChain(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	const ws = "audit-immutable"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: "Audit", KnowledgeRepo: "k"}); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer pool.Close()
		_, _ = pool.Exec(context.Background(), "DELETE FROM audit_events WHERE workspace_id = $1", ws)
		_, _ = pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", ws)
	})
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, ws, audit.Event{Actor: "a", Action: "x", ObjectType: "t", ObjectID: "1"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"UPDATE audit_events SET actor = 'evil' WHERE workspace_id = $1",
		"DELETE FROM audit_events WHERE workspace_id = $1",
	} {
		err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt, ws)
			return err
		})
		if err == nil {
			t.Fatalf("app role ran %q on the audit log", stmt)
		}
	}
	// A row without a hash after a hashed row is a gap, not legacy data.
	if _, err := pool.Exec(ctx, `INSERT INTO audit_events(id, workspace_id, actor, request_id, action, object_type, object_id, chain_seq)
		VALUES (gen_random_uuid(), $1, 'a', 'r', 'x', 't', '2', 2)`, ws); err != nil {
		t.Fatal(err)
	}
	err = app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error { return audit.Verify(ctx, tx, ws) })
	if !errors.Is(err, audit.ErrBrokenChain) {
		t.Fatalf("Verify = %v, want ErrBrokenChain", err)
	}
}
