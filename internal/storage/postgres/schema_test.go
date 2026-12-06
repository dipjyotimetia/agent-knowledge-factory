package postgres_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

var lifecycleTables = []string{"knowledge_claims", "claim_conflicts", "knowledge_lifecycle_events", "knowledge_withdrawals", "review_tasks"}

var retrievalTables = []string{"knowledge_sections", "knowledge_embeddings"}

var metricsIndexes = []string{"experience_runs_completed", "gap_events_by_state", "gap_reports_created", "gap_reports_recurrence", "proposal_merge_links_by_time",
	"query_logs_by_time", "publication_receipts_by_time", "execution_receipts_by_time", "release_quarantines_by_time", "revocation_events_by_time", "candidate_signals_by_run"}

func withDatabaseName(t *testing.T, dsn, name string) string {
	t.Helper()
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	uri.Path = "/" + name
	return uri.String()
}

// A fresh install has the lifecycle functions, and the runtime role can read
// every lifecycle table.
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

// The retrieval tables are under forced row-level security, and the runtime
// role can read them.
func Test34FFreshInstallHasRetrievalObjects(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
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

// 36-F: the learning metrics report reads bounded windows through these
// indexes, so a fresh install must have every one.
func Test36FreshInstallHasLearningMetricsIndexes(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	ctx := context.Background()
	var present int
	if err := admin.WithWorkspace(ctx, "none", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND indexname = ANY($1)`, metricsIndexes).Scan(&present)
	}); err != nil {
		t.Fatal(err)
	}
	if present != len(metricsIndexes) {
		t.Errorf("learning metrics indexes present %d, want %d", present, len(metricsIndexes))
	}
}
