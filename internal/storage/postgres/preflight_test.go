package postgres_test

import (
	"context"
	"maps"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// check returns the named check of a report, failing the test when absent.
func check(t *testing.T, r postgres.PreflightReport, name string) postgres.PreflightCheck {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %q check in %+v", name, r.Checks)
	return postgres.PreflightCheck{}
}

// migratedPair migrates the shared test database and returns the installer
// and runtime pools.
func migratedPair(t *testing.T) (installer, app *postgres.DB) {
	t.Helper()
	ctx := t.Context()
	ensureAppRole(t, adminDatabaseURL())
	installer, err := postgres.OpenInstaller(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(installer.Close)
	if err := installer.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := installer.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	app, err = postgres.Open(ctx, appDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return installer, app
}

func TestPreflightPassesOnMigratedBaseline(t *testing.T) {
	installer, app := migratedPair(t)
	ctx := t.Context()

	report, err := app.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Err(); err != nil {
		t.Fatalf("runtime preflight: %v", err)
	}
	for _, name := range []string{"postgres version", "extension vector", "extension pg_trgm", "text search config",
		"runtime role", "row-level security", "runtime privileges"} {
		if c := check(t, report, name); !c.OK {
			t.Fatalf("%s: %s", name, c.Detail)
		}
	}
	if c := check(t, report, "text search config"); c.Detail != "english" {
		t.Fatalf("default text search config = %q", c.Detail)
	}

	report, err = installer.Preflight(ctx, postgres.PreflightOptions{Migrations: migrations.Files, TextSearchConfig: "german"})
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Err(); err != nil {
		t.Fatalf("installer preflight: %v", err)
	}
	check(t, report, "schema")
	for _, c := range report.Checks {
		if c.Name == "runtime role" {
			t.Fatal("installer preflight ran the runtime role check")
		}
	}
}

func TestPreflightRefusesUnknownTextSearchConfig(t *testing.T) {
	_, app := migratedPair(t)
	report, err := app.Preflight(t.Context(), postgres.PreflightOptions{TextSearchConfig: "klingon"})
	if err != nil {
		t.Fatal(err)
	}
	c := check(t, report, "text search config")
	if c.OK || !strings.Contains(c.Detail, `"klingon"`) {
		t.Fatalf("text search check = %+v", c)
	}
	if err := report.Err(); err == nil || !strings.Contains(err.Error(), "text search config") {
		t.Fatalf("report err = %v", err)
	}
}

func TestPreflightRefusesPrivilegedRuntimeRole(t *testing.T) {
	migratedPair(t)
	// A superuser pool that is not the installer is what a misconfigured
	// AKF_DATABASE_URL looks like.
	super, err := postgres.Open(t.Context(), adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(super.Close)
	report, err := super.Preflight(t.Context(), postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "runtime role"); c.OK || !strings.Contains(c.Detail, "superuser") {
		t.Fatalf("runtime role check = %+v", c)
	}
}

func TestPreflightRefusesOperatorAsRuntimeRole(t *testing.T) {
	migratedPair(t)
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `DO $$ BEGIN
		CREATE ROLE akf_operator LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
	EXCEPTION WHEN duplicate_object THEN NULL; END $$`); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"ALTER ROLE akf_operator LOGIN PASSWORD 'akf'", "GRANT CONNECT ON DATABASE akf TO akf_operator"} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	installer, err := postgres.OpenInstaller(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(installer.Close)
	if err := installer.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	operator, err := postgres.Open(ctx, withUser(t, appDatabaseURL(), "akf_operator"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(operator.Close)
	report, err := operator.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "runtime role"); c.OK || !strings.Contains(c.Detail, "akf_operator") {
		t.Fatalf("runtime role check = %+v", c)
	}
	if c := check(t, report, "runtime privileges"); c.OK || !strings.Contains(c.Detail, "quarantines") {
		t.Fatalf("runtime privileges check = %+v", c)
	}
}

func TestPreflightInstallerSchemaChecks(t *testing.T) {
	installer, _ := migratedPair(t)
	ctx := t.Context()
	files := fstest.MapFS{}
	entries, err := migrations.Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		body, err := migrations.Files.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = &fstest.MapFile{Data: body}
	}

	// An older image: the database has a migration this build does not ship.
	older := fstest.MapFS{}
	maps.Copy(older, files)
	delete(older, "008_row_level_security.sql")
	report, err := installer.Preflight(ctx, postgres.PreflightOptions{Migrations: older})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "schema"); !c.OK || !strings.Contains(c.Detail, "008_row_level_security.sql") {
		t.Fatalf("older image schema check = %+v", c)
	}

	// A newer image: a migration is not applied yet.
	files["999_future.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;\n")}
	report, err = installer.Preflight(ctx, postgres.PreflightOptions{Migrations: files})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "schema"); c.OK || !strings.Contains(c.Detail, "999_future.sql") || !strings.Contains(c.Detail, "kfactory init") {
		t.Fatalf("pending schema check = %+v", c)
	}
	delete(files, "999_future.sql")

	// An edited migration.
	files["001_foundation.sql"] = &fstest.MapFile{Data: []byte("-- edited\n")}
	report, err = installer.Preflight(ctx, postgres.PreflightOptions{Migrations: files})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "schema"); c.OK || !strings.Contains(c.Detail, "changed after they were applied") {
		t.Fatalf("edited schema check = %+v", c)
	}
}

func TestPreflightFreshDatabase(t *testing.T) {
	ctx := t.Context()
	ensureAppRole(t, adminDatabaseURL())
	parent, err := pgxpool.New(ctx, adminDatabaseURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parent.Close)
	name := "akf_pre_" + uuid.NewString()[:8]
	if _, err := parent.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = parent.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
	})
	if _, err := parent.Exec(ctx, "GRANT CONNECT ON DATABASE "+pgx.Identifier{name}.Sanitize()+" TO akf_app"); err != nil {
		t.Fatal(err)
	}
	installer, err := postgres.OpenInstaller(ctx, withDatabaseName(t, adminDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(installer.Close)

	// Before migrating, an extension the server offers passes.
	report, err := installer.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Err(); err != nil {
		t.Fatalf("pre-migration preflight: %v", err)
	}
	if c := check(t, report, "extension vector"); !strings.Contains(c.Detail, "available") {
		t.Fatalf("vector check = %+v", c)
	}
	// With the migrations, it must be installed and applied.
	report, err = installer.Preflight(ctx, postgres.PreflightOptions{Migrations: migrations.Files})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "extension vector"); c.OK {
		t.Fatalf("vector check before migration = %+v", c)
	}
	if c := check(t, report, "schema"); c.OK || !strings.Contains(c.Detail, "no migrations") {
		t.Fatalf("schema check before migration = %+v", c)
	}

	// The runtime role on an unmigrated database fails, without a query error.
	app, err := postgres.Open(ctx, withDatabaseName(t, appDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	report, err = app.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c := check(t, report, "row-level security"); c.OK || !strings.Contains(c.Detail, "workspaces is missing") {
		t.Fatalf("rls check before migration = %+v", c)
	}
	if c := check(t, report, "runtime privileges"); c.OK {
		t.Fatalf("privileges check before migration = %+v", c)
	}

	// After migrating, a table whose row-level security is not forced fails.
	if err := installer.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := installer.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	report, err = app.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := report.Err(); err != nil {
		t.Fatalf("runtime preflight after migration: %v", err)
	}
	admin, err := pgxpool.New(ctx, withDatabaseName(t, adminDatabaseURL(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	for _, stmt := range []string{
		"ALTER TABLE gap_reports NO FORCE ROW LEVEL SECURITY",
		"CREATE TABLE stray_tenant_rows (workspace_id text NOT NULL)",
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	report, err = app.Preflight(ctx, postgres.PreflightOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := check(t, report, "row-level security")
	if c.OK || !strings.Contains(c.Detail, "gap_reports") || !strings.Contains(c.Detail, "stray_tenant_rows") {
		t.Fatalf("rls check = %+v", c)
	}
}

func withUser(t *testing.T, dsn, user string) string {
	t.Helper()
	uri := withDatabaseName(t, dsn, "akf")
	i := strings.Index(uri, "://")
	j := strings.Index(uri, "@")
	if i < 0 || j < 0 {
		t.Fatalf("dsn has no user: %s", dsn)
	}
	return uri[:i+3] + user + ":akf" + uri[j:]
}
