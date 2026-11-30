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

var retrievalTables = []string{"knowledge_sections", "knowledge_embeddings"}

// 34-F: migration 019 upgrades a database that already has indexed items, in
// place. The items stay served and unchanged, the new tables start empty and
// are workspace-isolated under forced row-level security, the runtime role can
// fill them but not rewrite them, and a second run is a no-op.
func Test34FUpgradeFrom018KeepsIndexedItemsAndIsolatesTheNewTables(t *testing.T) {
	ctx := context.Background()
	admin, name := databaseAtMigration(t, "019", 18)
	const ws, other = "retrieval-upgrade", "retrieval-other"
	for _, id := range []string{ws, other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id}); err != nil {
			t.Fatal(err)
		}
	}
	itemID := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,metadata,approved)
			VALUES($1,$2,'kb://legacy/a','concept','legacy','# Heading\n\nlegacy text','legacysha','a.md','stable','verified','{"sources":[]}'::jsonb,true)`, itemID, ws)
		return err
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
		var items int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND body LIKE '%legacy text%'`, ws).Scan(&items); err != nil || items != 1 {
			t.Errorf("legacy items %d %v", items, err)
		}
		for _, table := range retrievalTables {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s: %d rows %v", table, n, err)
			}
		}
		// The runtime role writes a section for its own workspace.
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,heading_path,body,body_digest,byte_start,byte_end)
			VALUES($1,$2,0,'s0-aaaaaaaaaaaa','Heading','legacy text',repeat('a',64),0,11)`, ws, itemID); err != nil {
			t.Errorf("insert own section: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var forced int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname = ANY($1) AND relrowsecurity AND relforcerowsecurity`, retrievalTables).Scan(&forced)
	}); err != nil || forced != len(retrievalTables) {
		t.Fatalf("forced row-level security on %d of %d tables: %v", forced, len(retrievalTables), err)
	}
	denied := func(workspace, stmt string, args ...any) error {
		return app.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt, args...)
			return err
		})
	}
	// A section cannot be written for another workspace, with another
	// workspace's item, or rewritten.
	if err := denied(other, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,heading_path,body,body_digest,byte_start,byte_end)
		VALUES($1,$2,1,'s1-aaaaaaaaaaaa','','x',repeat('b',64),0,1)`, other, itemID); err == nil {
		t.Error("a section was attached to another workspace's item")
	}
	if err := denied(ws, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,heading_path,body,body_digest,byte_start,byte_end)
		VALUES($1,$2,2,'s2-aaaaaaaaaaaa','','x',repeat('b',64),0,1)`, other, itemID); err == nil {
		t.Error("a section labelled with another workspace was written")
	}
	if err := denied(ws, `UPDATE knowledge_sections SET body='rewritten'`); err == nil {
		t.Error("the runtime role rewrote a section")
	}
	if err := denied(ws, `INSERT INTO knowledge_sections(workspace_id,knowledge_item_id,ordinal,section_id,heading_path,body,body_digest,byte_start,byte_end)
		VALUES($1,$2,3,'bad id','','x',repeat('b',64),0,1)`, ws, itemID); err == nil {
		t.Error("a malformed section id was accepted")
	}
	if err := denied(ws, `INSERT INTO knowledge_embeddings(workspace_id,content_digest,model,model_version,dimension,data_policy,embedding)
		VALUES($1,repeat('c',64),'m','v',3,'p',ARRAY[1,2]::real[])`, ws); err == nil {
		t.Error("an embedding of the wrong dimension was accepted")
	}
	// Deleting the item removes its sections.
	if err := denied(ws, `DELETE FROM knowledge_items WHERE id=$1`, itemID); err != nil {
		t.Fatal(err)
	}
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_sections`).Scan(&n); err != nil || n != 0 {
			t.Errorf("sections outlived their item: %d %v", n, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatalf("applying again must be a no-op: %v", err)
	}
}

// A fresh install has the same objects, constraints and grants as an upgrade.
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
