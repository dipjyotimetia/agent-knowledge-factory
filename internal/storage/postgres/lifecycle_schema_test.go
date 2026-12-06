package postgres_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

var lifecycleTables = []string{"knowledge_claims", "claim_conflicts", "knowledge_lifecycle_events", "knowledge_withdrawals", "review_tasks"}

// A fresh install has the lifecycle functions and tables, usable by the app role.
func Test33EFreshInstallHasLifecycleObjects(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	var n int
	if err := admin.WithWorkspace(ctx, "none", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('knowledge_content_digest','knowledge_lifecycle_ok','knowledge_withdrawn')`).Scan(&n)
	}); err != nil || n != 3 {
		t.Fatalf("functions %d %v", n, err)
	}
	if err := app.WithWorkspace(ctx, "none", func(ctx context.Context, tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT knowledge_lifecycle_ok('{"lifecycle":{"scope":"team:x"}}'::jsonb, now())`).Scan(&ok); err != nil {
			return err
		}
		if ok {
			t.Error("a narrow scope was allowed")
		}
		for _, table := range lifecycleTables {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Errorf("%s: %v", table, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
