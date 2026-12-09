// Package testutil opens the local Postgres used by integration tests.
package testutil

import (
	"net/url"
	"os"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AdminDSN is the superuser connection used only to migrate and create workspaces.
func AdminDSN() string {
	if dsn := os.Getenv("AKF_TEST_ADMIN_DSN"); dsn != "" {
		return dsn
	}
	return "postgres:///akf?host=/var/run/postgresql&sslmode=disable"
}

// AppDSN is the non-superuser API role.
func AppDSN() string {
	if dsn := os.Getenv("AKF_TEST_APP_DSN"); dsn != "" {
		return dsn
	}
	return "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
}

// OperatorDSN is the non-superuser operator role used by publication control.
func OperatorDSN() string {
	if dsn := os.Getenv("AKF_TEST_OPERATOR_DSN"); dsn != "" {
		return dsn
	}
	uri, err := url.Parse(AppDSN())
	if err != nil {
		return ""
	}
	uri.User = url.UserPassword("akf_operator", "akf")
	return uri.String()
}

// OpenOperator connects as the operator role after OpenMigrated has run.
func OpenOperator(t *testing.T) *postgres.DB {
	t.Helper()
	db, err := postgres.Open(t.Context(), OperatorDSN())
	if err != nil {
		t.Fatalf("operator database: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

// OpenMigrated migrates as the installer and returns the API connection.
func OpenMigrated(t *testing.T) (admin *postgres.DB, app *postgres.DB) {
	t.Helper()
	ctx := t.Context()
	ensureRole(t)
	admin, err := postgres.OpenInstaller(ctx, AdminDSN())
	if err != nil {
		t.Fatalf("installer database: %v", err)
	}
	t.Cleanup(admin.Close)
	if err := admin.Migrate(ctx, migrations.Files); err != nil {
		t.Fatal(err)
	}
	if err := admin.GrantAppRole(ctx, "akf_app"); err != nil {
		t.Fatal(err)
	}
	app, err = postgres.Open(ctx, AppDSN())
	if err != nil {
		t.Fatalf("app database: %v", err)
	}
	t.Cleanup(app.Close)
	return admin, app
}

func ensureRole(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `
		DO $$ BEGIN
			CREATE ROLE akf_app LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`); err != nil {
		t.Fatal(err)
	}
	// The database named in AKF_TEST_ADMIN_DSN, not a fixed name.
	if _, err := pool.Exec(ctx, `DO $$ BEGIN EXECUTE format('GRANT CONNECT ON DATABASE %I TO akf_app', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	// The operator role is created by the test harness with a login. Migration
	// 011 creates it without a login when it is absent.
	if _, err := pool.Exec(ctx, `
		DO $$ BEGIN
			CREATE ROLE akf_operator LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
		EXCEPTION WHEN duplicate_object THEN NULL;
		END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ALTER ROLE akf_operator LOGIN PASSWORD 'akf'"); err != nil {
		t.Fatal(err)
	}
}
