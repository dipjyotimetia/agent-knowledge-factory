package postgres_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

var retrievalTables = []string{"knowledge_sections", "knowledge_edges", "knowledge_embeddings"}

// A fresh install has the retrieval tables under forced row-level security,
// readable by the app role.
func Test34FFreshInstallHasRetrievalObjects(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	if err := admin.WithWorkspace(ctx, "none", func(ctx context.Context, tx pgx.Tx) error {
		var forced int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname = ANY($1) AND relrowsecurity AND relforcerowsecurity`, retrievalTables).Scan(&forced); err != nil || forced != len(retrievalTables) {
			t.Errorf("forced row-level security on %d tables: %v", forced, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, "none", func(ctx context.Context, tx pgx.Tx) error {
		for _, table := range retrievalTables {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Errorf("%s: %v", table, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
