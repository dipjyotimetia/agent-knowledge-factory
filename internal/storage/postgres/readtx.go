package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WithWorkspaceRead runs fn in one REPEATABLE READ transaction whose
// row-level security setting is the workspace. Every statement of fn reads the
// same snapshot, taken at the transaction's first statement, so a read that
// checks the published pointer and then reads rows sees the rows of that
// pointer and no other, without taking a lock that a writer must wait for.
//
// The transaction is read-only, unless the context carries a transaction
// fence (WithTransactionFence): a fence locks its lease row, so the fence is
// still checked and the transaction stays read-write. The statement timeout
// rules are the same as WithWorkspace.
func (db *DB) WithWorkspaceRead(ctx context.Context, workspaceID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	check, fenced := ctx.Value(transactionFenceKey{}).(func(context.Context, pgx.Tx, string) error)
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if fenced {
		opts.AccessMode = pgx.ReadWrite
	}
	tx, err := db.pool.BeginTx(ctx, opts)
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
	timeout := db.StatementTimeout
	if override, ok := ctx.Value(statementTimeoutKey{}).(time.Duration); ok {
		timeout = override
	}
	if timeout > 0 {
		if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", fmt.Sprintf("%d", timeout.Milliseconds())); err != nil {
			return fmt.Errorf("set statement timeout: %w", err)
		}
	}
	if fenced {
		if err := check(ctx, tx, workspaceID); err != nil {
			return err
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
