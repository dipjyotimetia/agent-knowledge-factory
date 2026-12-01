package postgres_test

import (
	"context"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMigrateIsSafeConcurrently(t *testing.T) {
	ctx := context.Background()
	admin, err := postgres.Open(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	admin.Installer = true
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = admin.Migrate(ctx, migrations.Files)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("migrate %d: %v", i, err)
		}
	}
}

func TestMigrationChecksumOrderAndBackfill(t *testing.T) {
	ctx := context.Background()
	parent, err := pgxpool.New(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parent.Close)
	name := "akf_mig_" + uuid.NewString()[:8]
	if _, err := parent.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = parent.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize())
	})
	admin, err := postgres.Open(ctx, withDatabaseName(t, adminDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	admin.Installer = true
	files := fstest.MapFS{
		"002_second.sql": &fstest.MapFile{Data: []byte("SELECT 1;\n")},
	}
	if err := admin.Migrate(ctx, files); err != nil {
		t.Fatal(err)
	}
	if _, err := parent.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	conn, err := pgxpool.New(ctx, withDatabaseName(t, adminDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if _, err := conn.Exec(ctx, `UPDATE schema_migrations SET checksum = NULL WHERE version = '002_second.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := admin.Migrate(ctx, files); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	files["002_second.sql"] = &fstest.MapFile{Data: []byte("SELECT 2;\n")}
	if err := admin.Migrate(ctx, files); err == nil || !contains(err.Error(), "changed after it was applied") {
		t.Fatalf("edited migration err = %v", err)
	}
	files["002_second.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;\n")}
	files["001_first.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;\n")}
	if err := admin.Migrate(ctx, files); err == nil || !contains(err.Error(), "out-of-order") {
		t.Fatalf("out of order err = %v", err)
	}
}

func contains(s, part string) bool {
	return len(s) >= len(part) && (s == part || len(part) == 0 || (len(s) > 0 && (stringIndex(s, part) >= 0)))
}

func stringIndex(s, part string) int {
	for i := 0; i+len(part) <= len(s); i++ {
		if s[i:i+len(part)] == part {
			return i
		}
	}
	return -1
}
