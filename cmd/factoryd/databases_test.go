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
	server := newHTTPServer(":0", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), 30*time.Second)
	if server.ReadTimeout != 30*time.Second {
		t.Fatalf("read timeout %s", server.ReadTimeout)
	}
}

func TestOpenDatabasesModes(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	ctx := context.Background()
	admin := adminDSN(t)
	app := appDSN(t)

	t.Run("installer url", func(t *testing.T) {
		t.Setenv("AKF_MIGRATE_ON_START", "1")
		db, err := openDatabases(ctx, config.Config{InstallerDatabaseURL: admin, DatabaseURL: app}, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		if err := db.CheckUnprivileged(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no installer outside dev", func(t *testing.T) {
		t.Setenv("AKF_MIGRATE_ON_START", "1")
		_, err := openDatabases(ctx, config.Config{DatabaseURL: app}, log)
		if err == nil || !strings.Contains(err.Error(), "AKF_INSTALLER_DATABASE_URL") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no installer in dev", func(t *testing.T) {
		t.Setenv("AKF_MIGRATE_ON_START", "1")
		db, err := openDatabases(ctx, config.Config{DatabaseURL: admin, Dev: true}, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
	})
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
