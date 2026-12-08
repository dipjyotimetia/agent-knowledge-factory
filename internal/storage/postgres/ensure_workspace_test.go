package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// `kfactory init` runs on every install and upgrade, so a second run against
// the same workspace must succeed, and a run that names another knowledge
// repository must not silently keep the stored one.
func TestEnsureWorkspaceIsIdempotent(t *testing.T) {
	ctx := t.Context()
	plain, err := postgres.Open(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatalf("superuser database: %v", err)
	}
	t.Cleanup(plain.Close)
	ws := postgres.Workspace{ID: "ensure-ws", DisplayName: "Ensure", KnowledgeRepo: "acme/knowledge", KnowledgeRoot: "kb"}
	if _, _, err := plain.EnsureWorkspace(ctx, ws); err == nil {
		t.Fatal("a connection that is not the installer created a workspace")
	}
	admin, err := postgres.OpenInstaller(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatalf("installer database: %v", err)
	}
	t.Cleanup(admin.Close)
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

	created, changed, err := admin.EnsureWorkspace(ctx, ws)
	if err != nil || !created || changed != nil {
		t.Fatalf("first run: created=%v changed=%v err=%v", created, changed, err)
	}
	created, changed, err = admin.EnsureWorkspace(ctx, ws)
	if err != nil || created || changed != nil {
		t.Fatalf("second run: created=%v changed=%v err=%v", created, changed, err)
	}
	other := ws
	other.KnowledgeRepo = "acme/other"
	if _, _, err := admin.EnsureWorkspace(ctx, other); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a different repository was accepted: %v", err)
	}
	other = ws
	other.KnowledgeRoot = "KB"
	if _, _, err := admin.EnsureWorkspace(ctx, other); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a different root was accepted: %v", err)
	}
	// GitHub repository names are case-insensitive; publication compares them
	// with EqualFold, and so does init.
	other = ws
	other.KnowledgeRepo = "Acme/Knowledge"
	if _, changed, err := admin.EnsureWorkspace(ctx, other); err != nil || changed != nil {
		t.Fatalf("a repository differing only in case was refused: changed=%v err=%v", changed, err)
	}
}

// A changed display name or retention window in the config is applied to the
// existing workspace and reported; a zero retention keeps the stored one.
func TestEnsureWorkspaceAppliesConfigChanges(t *testing.T) {
	ctx := t.Context()
	admin, err := postgres.OpenInstaller(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatalf("installer database: %v", err)
	}
	t.Cleanup(admin.Close)
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	ws := postgres.Workspace{ID: "ensure-ws-update", DisplayName: "Old", KnowledgeRepo: "acme/knowledge", KnowledgeRoot: "kb"}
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
	if _, _, err := admin.EnsureWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	read := func() (string, int, string) {
		var display, sha string
		var days int
		if err := admin.WithWorkspace(ctx, ws.ID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT display_name, retention_days, published_sha FROM workspaces WHERE id=$1`, ws.ID).Scan(&display, &days, &sha)
		}); err != nil {
			t.Fatal(err)
		}
		return display, days, sha
	}
	if _, days, _ := read(); days != 30 {
		t.Fatalf("default retention = %d", days)
	}
	next := ws
	next.DisplayName, next.RetentionDays = "New", 90
	_, changed, err := admin.EnsureWorkspace(ctx, next)
	if err != nil || strings.Join(changed, ", ") != `display_name "Old" -> "New", retention_days 30 -> 90` {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if display, days, sha := read(); display != "New" || days != 90 || sha != "" {
		t.Fatalf("stored = %q %d %q", display, days, sha)
	}
	next.RetentionDays = 0
	if _, changed, err := admin.EnsureWorkspace(ctx, next); err != nil || changed != nil {
		t.Fatalf("zero retention: changed=%v err=%v", changed, err)
	}
	if _, days, _ := read(); days != 90 {
		t.Fatalf("zero retention reset the window to %d", days)
	}
}
