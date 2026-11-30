package postgres_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var lifecycleTables = []string{"knowledge_claims", "claim_conflicts", "knowledge_lifecycle_events", "knowledge_withdrawals", "review_tasks"}

// 33-E: migration 018 upgrades a database that has KF-31 and KF-32 data in
// place. Legacy items are kept and still pass the read-time lifecycle check,
// carry no authority, and lose only the review time that was never a review.
// The new tables are workspace-isolated and a second run is a no-op.
func Test33EUpgradeFrom017KeepsLegacyItemsAndGrantsNoAuthority(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "018", 17)
	const ws = "lifecycle-upgrade"
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		for i, uri := range []string{"kb://legacy/a", "kb://legacy/b"} {
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,metadata,approved,last_reviewed_at)
				VALUES($1,$2,$3,'concept','t','legacy text',$4,$5,'stable','verified','{"sources":[]}'::jsonb,true,now())`,
				uuid.NewString(), ws, uri, "legacysha", []string{"a.md", "b.md"}[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	err = app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var items, reviewed, served int
		if err := tx.QueryRow(ctx, `SELECT count(*), count(last_reviewed_at), count(*) FILTER (WHERE knowledge_lifecycle_ok(metadata, now())
			AND NOT knowledge_withdrawn(workspace_id, uri, title, description, body, true)) FROM knowledge_items WHERE workspace_id=$1`, ws).Scan(&items, &reviewed, &served); err != nil {
			return err
		}
		if items != 2 || reviewed != 0 || served != 2 {
			t.Errorf("items=%d reviewed=%d served=%d", items, reviewed, served)
		}
		for _, table := range lifecycleTables {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: %d rows %v", table, n, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Forced row-level security on every new table.
	var forced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname = ANY($1) AND relrowsecurity AND relforcerowsecurity`, lifecycleTables).Scan(&forced)
	}); err != nil || forced != len(lifecycleTables) {
		t.Fatalf("forced row-level security on %d of %d tables: %v", forced, len(lifecycleTables), err)
	}
	// The runtime role cannot withdraw knowledge, and a conflict candidate kind is
	// accepted while an unknown kind is still refused.
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,withdrawn_by,generation_after) VALUES($1,gen_random_uuid(),'kb://legacy/a','incident','x',1)`, ws)
		return err
	}); err == nil {
		t.Error("the runtime role withdrew an item")
	}
	insertKind := func(kind string) error {
		return admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,observed_release,window_start,first_seen,last_seen,severity,status)
				VALUES($1,gen_random_uuid(),1,$2,repeat('a',64),repeat('b',64),'t','conflict_unresolved','kb://conflict/x','unknown',now(),now(),now(),'high','observed')`, ws, kind)
			return err
		})
	}
	if err := insertKind("knowledge-conflict"); err != nil {
		t.Errorf("conflict kind refused: %v", err)
	}
	if err := insertKind("made-up"); err == nil {
		t.Error("an unknown candidate kind was accepted")
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("applying again must be a no-op: %v", err)
	}
}

// A fresh install has the same objects and grants as an upgrade.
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
