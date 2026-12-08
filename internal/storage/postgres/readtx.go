package postgres

import (
	"context"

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
	check := transactionFence(ctx)
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if check != nil {
		opts.AccessMode = pgx.ReadWrite
	}
	return db.workspaceTx(ctx, opts, workspaceID, db.statementTimeout(ctx), check, fn)
}
