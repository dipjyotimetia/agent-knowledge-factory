package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// `kfactory init` runs on every install and upgrade, so a second run against
// the same workspace must succeed, and a run that names another knowledge
// repository must not silently keep the stored one.
func TestEnsureWorkspaceIsIdempotent(t *testing.T) {
	ctx := context.Background()
	admin, err := postgres.Open(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatalf("installer database: %v", err)
	}
	t.Cleanup(admin.Close)
	ws := postgres.Workspace{ID: "ensure-ws", DisplayName: "Ensure", KnowledgeRepo: "acme/knowledge", KnowledgeRoot: "kb"}
	if _, err := admin.EnsureWorkspace(ctx, ws); err == nil {
		t.Fatal("a connection that is not the installer created a workspace")
	}
	admin.Installer = true
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		pool, err := pgxpool.New(context.Background(), adminDatabaseURL())
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		if _, err := pool.Exec(context.Background(), "DELETE FROM workspaces WHERE id = $1", ws.ID); err != nil {
			t.Fatal(err)
		}
	}
	drop()
	t.Cleanup(drop)

	created, err := admin.EnsureWorkspace(ctx, ws)
	if err != nil || !created {
		t.Fatalf("first run: created=%v err=%v", created, err)
	}
	created, err = admin.EnsureWorkspace(ctx, ws)
	if err != nil || created {
		t.Fatalf("second run: created=%v err=%v", created, err)
	}
	other := ws
	other.KnowledgeRepo = "acme/other"
	if _, err := admin.EnsureWorkspace(ctx, other); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a different repository was accepted: %v", err)
	}
}
