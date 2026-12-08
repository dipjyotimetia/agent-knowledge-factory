package postgres

import (
	"context"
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
	return db.workspaceTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, workspaceID, statementTimeout, nil, fn)
}
