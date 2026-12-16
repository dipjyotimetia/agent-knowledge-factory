package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWirePublication(t *testing.T) {
	_, disabled, err := wirePublication(config.Config{}, nil, nil, func(string) string { return "" })
	if err != nil || !disabled {
		t.Fatalf("disabled=%v err=%v", disabled, err)
	}
	_, disabled, err = wirePublication(config.Config{}, nil, nil, func(key string) string {
		if key == "GITHUB_APP_ID" {
			return "1"
		}
		return ""
	})
	if err == nil || disabled {
		t.Fatalf("configured failure disabled=%v err=%v", disabled, err)
	}
}

func TestHTTPServerReadTimeout(t *testing.T) {
	server := newHTTPServer(":0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), httpTimeouts{Read: 30 * time.Second, Write: 40 * time.Second})
	if server.ReadTimeout != 30*time.Second || server.WriteTimeout != 40*time.Second || server.IdleTimeout == 0 {
		t.Fatalf("timeouts read=%s write=%s idle=%s", server.ReadTimeout, server.WriteTimeout, server.IdleTimeout)
	}
}

func TestOpenDatabasesModes(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	ctx := context.Background()
	admin := adminDSN(t)
	app := appDSN(t)
	ensureAppRole(t, admin)

	t.Run("installer url", func(t *testing.T) {
		db, err := openDatabases(ctx, config.Config{InstallerDatabaseURL: admin, DatabaseURL: app, Switches: config.Switches{MigrateOnStart: true}}, log, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		if err := db.CheckUnprivileged(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no installer outside dev", func(t *testing.T) {
		_, err := openDatabases(ctx, config.Config{DatabaseURL: app, Switches: config.Switches{MigrateOnStart: true}}, log, noEnv)
		if err == nil || !strings.Contains(err.Error(), "AKF_INSTALLER_DATABASE_URL") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no installer in dev", func(t *testing.T) {
		db, err := openDatabases(ctx, config.Config{DatabaseURL: admin, Dev: true, Switches: config.Switches{MigrateOnStart: true}}, log, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
	})
	preflight := config.Database{Preflight: true}
	t.Run("preflight with installer url", func(t *testing.T) {
		db, err := openDatabases(ctx, config.Config{InstallerDatabaseURL: admin, DatabaseURL: app, Database: preflight, Switches: config.Switches{MigrateOnStart: true}}, log, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
	})
	t.Run("preflight without migrating", func(t *testing.T) {
		db, err := openDatabases(ctx, config.Config{DatabaseURL: app, Database: preflight}, log, noEnv)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
	})
	t.Run("preflight refuses an unknown text search config", func(t *testing.T) {
		env := func(key string) string {
			if key == "SEARCH_TEXT_SEARCH_CONFIG" {
				return "german"
			}
			return ""
		}
		db, err := openDatabases(ctx, config.Config{DatabaseURL: app, Database: preflight}, log, env)
		if err != nil {
			t.Fatalf("german: %v", err)
		}
		db.Close()
		env = func(key string) string {
			if key == "SEARCH_TEXT_SEARCH_CONFIG" {
				return "klingon"
			}
			return ""
		}
		if _, err := openDatabases(ctx, config.Config{DatabaseURL: app, Database: preflight}, log, env); err == nil {
			t.Fatal("unknown text search config accepted")
		}
	})
	t.Run("preflight refuses a superuser serving role", func(t *testing.T) {
		_, err := openDatabases(ctx, config.Config{DatabaseURL: admin, Dev: true, Database: preflight}, log, noEnv)
		if err == nil || !strings.Contains(err.Error(), "superuser") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("preflight refuses the dev same-url migration", func(t *testing.T) {
		_, err := openDatabases(ctx, config.Config{DatabaseURL: admin, Dev: true, Database: preflight, Switches: config.Switches{MigrateOnStart: true}}, log, noEnv)
		if err == nil || !strings.Contains(err.Error(), "AKF_DB_PREFLIGHT") {
			t.Fatalf("err = %v", err)
		}
	})
}

func noEnv(string) string { return "" }

func ensureAppRole(t *testing.T, admin string) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, admin)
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
	if _, err := pool.Exec(ctx, "GRANT CONNECT ON DATABASE akf TO akf_app"); err != nil {
		t.Fatal(err)
	}
}

func adminDSN(t *testing.T) string {
	t.Helper()
	if v := getenv("AKF_TEST_ADMIN_DSN"); v != "" {
		return v
	}
	return "postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable"
}

func appDSN(t *testing.T) string {
	t.Helper()
	if v := getenv("AKF_TEST_APP_DSN"); v != "" {
		return v
	}
	return "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
}

func getenv(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}
