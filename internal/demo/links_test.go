package demo_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// linkRetrievalCase records the explicit link between a gap and the case that
// proves it (execution replay). A gap is verified only through such a link: the words of
// the gap are never matched against the answer of a case.
func linkRetrievalCase(t *testing.T, app *postgres.DB, workspace, gapID, caseID string) {
	t.Helper()
	err := app.WithWorkspace(t.Context(), workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2,$3)`, workspace, gapID, caseID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
