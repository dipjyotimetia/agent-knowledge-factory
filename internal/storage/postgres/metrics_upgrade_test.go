package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var metricsIndexes = []string{"experience_runs_completed", "gap_events_by_state", "gap_reports_created", "gap_reports_recurrence", "proposal_merge_links_by_time",
	"query_logs_by_time", "publication_receipts_by_time", "execution_receipts_by_time", "release_quarantines_by_time", "revocation_events_by_time", "candidate_signals_by_run"}

func tableSet(t *testing.T, db *postgres.DB) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := db.WithWorkspace(context.Background(), "", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			out[n] = true
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// 36-F: migration 022 upgrades a database at migration 020 in place. It adds
// indexes and nothing else: no table, no column and no stored counter. Legacy
// verification is left as it was and is reported as legacy, never as proof. The
// report runs on the upgraded data as the non-superuser application role, a
// second run of the migration is a no-op, and number 021 stays unused.
func Test36UpgradeFrom020AddsIndexesOnlyAndReportsLegacyAsLegacy(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "022", 20)
	const ws = "metrics-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	gap := uuid.NewString()
	published, verified := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature,proof_kind,created_at)
			VALUES($1,$2,'legacy','legacy-task','c','s','o','e','legacy-1','verified','d','f','legacy-unverified',$3)`, gap, ws, published.Add(-24*time.Hour)); err != nil {
			return err
		}
		for _, e := range []struct {
			to string
			at time.Time
		}{{"published", published}, {"verified", verified}} {
			if _, err := tx.Exec(ctx, `INSERT INTO gap_events(id,workspace_id,gap_id,to_state,actor,reason,created_at) VALUES($1,$2,$3,$4,'legacy','legacy',$5)`,
				uuid.NewString(), ws, gap, e.to, e.at); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := tableSet(t, admin)
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("a second run must be a no-op: %v", err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	after := tableSet(t, admin)
	// 022 adds indexes only. Later migrations may add tables; those are named
	// here so an unexpected table still fails this upgrade. Migration 027 adds
	// the webhook tables. Migration 028 adds the ANN table. Migration 029
	// alters evaluation_runs and adds no table. Migration 037 adds the release
	// notification outbox.
	later := map[string]bool{
		"source_webhook_receipts":  true,
		"source_sync_requests":     true,
		"knowledge_ann_embeddings": true,
		// Migration 031 adds the audit chain genesis table.
		"audit_chain_genesis": true,
		// Migration 033 adds the erasure ledger.
		"erasure_requests": true,
		// Migration 037 adds the release notification outbox.
		"release_notifications":           true,
		"release_notification_deliveries": true,
	}
	for table := range after {
		if !before[table] && !later[table] {
			t.Errorf("migration 022 created table %s", table)
		}
	}
	var present []string
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND indexname = ANY($1)`, metricsIndexes)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			present = append(present, n)
		}
		var versions []string
		vrows, err := tx.Query(ctx, `SELECT version FROM schema_migrations WHERE version >= '020' ORDER BY version`)
		if err != nil {
			return err
		}
		defer vrows.Close()
		for vrows.Next() {
			var v string
			if err := vrows.Scan(&v); err != nil {
				return err
			}
			versions = append(versions, v)
		}
		has020, has022 := false, false
		for _, v := range versions {
			if strings.HasPrefix(v, "021") {
				t.Errorf("021 is reserved and was applied: %s in %v", v, versions)
			}
			has020 = has020 || v == "020_execution_replay.sql"
			has022 = has022 || v == "022_learning_metrics.sql"
		}
		if !has020 || !has022 {
			t.Errorf("migrations applied %v: 020 and 022 must be present and 021 must be absent", versions)
		}
		return vrows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(present) != len(metricsIndexes) {
		t.Errorf("indexes present %v, want %v", present, metricsIndexes)
	}

	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	svc := learningmetrics.New(app, ws, config.Metrics{MinSample: 1})
	svc.Now = func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) }
	rep, err := svc.Compute(ctx, learningmetrics.Params{From: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rep.Metrics {
		switch m.ID {
		case learningmetrics.VerifiedGapRate:
			if m.Numerator == nil || *m.Numerator != 0 || m.Denominator == nil || *m.Denominator != 1 {
				t.Errorf("legacy verification must not be valid proof: %+v", m)
			}
			for _, d := range m.Details {
				if d.Name == "legacy_unverified_gaps" && (d.Value == nil || *d.Value != 1) {
					t.Errorf("the legacy gap must be reported as legacy: %+v", d)
				}
			}
		case learningmetrics.KnowledgeRecurrenceRate:
			if m.Denominator == nil || *m.Denominator != 0 || m.Value != nil {
				t.Errorf("a legacy gap is not a verified gap for recurrence: %+v", m)
			}
		}
	}
}
