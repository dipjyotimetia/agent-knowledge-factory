package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 36-F: a report reads one consistent snapshot. The transaction is read-only,
// repeatable read, scoped to the workspace and bounded by a statement timeout.
func Test36FSnapshotTransactionIsReadOnlyConsistentAndBounded(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	_ = admin
	err := app.WithWorkspaceSnapshot(ctx, "some-workspace", 3*time.Second, func(ctx context.Context, tx pgx.Tx) error {
		var level, ro, ws, timeout string
		if err := tx.QueryRow(ctx, `SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only'), current_setting('akf.workspace_id'), current_setting('statement_timeout')`).
			Scan(&level, &ro, &ws, &timeout); err != nil {
			return err
		}
		if level != "repeatable read" || ro != "on" || ws != "some-workspace" || timeout != "3s" {
			t.Errorf("isolation %q read-only %q workspace %q timeout %q", level, ro, ws, timeout)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = app.WithWorkspaceSnapshot(ctx, "some-workspace", time.Second, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count) VALUES(gen_random_uuid(),'some-workspace','x',0)`)
		return err
	})
	var write *pgconn.PgError
	if !errors.As(err, &write) || write.Code != "25006" {
		t.Errorf("a snapshot must refuse writes, got %v", err)
	}
	// The timeout is enforced by the server, not by a sleep in the test.
	err = app.WithWorkspaceSnapshot(ctx, "w", 100*time.Millisecond, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT pg_sleep(5)`)
		return err
	})
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "57014" {
		t.Errorf("a slow statement must be cancelled by the server: %v", err)
	}
}
