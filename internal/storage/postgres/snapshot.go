package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WithWorkspaceSnapshot runs fn in one read-only REPEATABLE READ transaction
// whose row-level security setting is the workspace. Every statement of fn sees
// the same committed state, so a report built from several queries is
// internally consistent, and it cannot write. statementTimeout bounds each
// statement on the server. It is the read side of a report: nothing it runs can
// change what it measures.
func (db *DB) WithWorkspaceSnapshot(ctx context.Context, workspaceID string, statementTimeout time.Duration, fn func(ctx context.Context, tx pgx.Tx) error) error {
	tx, err := db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('akf.workspace_id', $1, true)", workspaceID); err != nil {
		return fmt.Errorf("set workspace: %w", err)
	}
	if err := setAuthzTags(ctx, tx); err != nil {
		return err
	}
	if statementTimeout > 0 {
		// set_config with is_local scopes the timeout to this transaction.
		if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", fmt.Sprintf("%d", statementTimeout.Milliseconds())); err != nil {
			return fmt.Errorf("set timeout: %w", err)
		}
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
