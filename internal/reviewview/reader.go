// Package reviewview reads proposal and evaluation summaries. The API uses it
// so handlers do not embed that SQL or import the workflow package.
package reviewview

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ProposalsSQL lists recent proposals for a workspace. $1 is the workspace:
// every statement here names it as well as relying on row-level security.
const ProposalsSQL = `
		SELECT id::text, decision, approval_status, coalesce(git_pr_url, '')
		FROM proposals WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50
	`

// EvaluationsSQL returns public evaluation and publication summaries. $1 is
// the workspace.
// Candidate UUIDs and per-case results stay private.
const EvaluationsSQL = `
    SELECT id, phase, passed, failed, critical_regressions, outcome, reason, knowledge_sha, proposal_id
    FROM (
        SELECT id::text, phase, passed, failed, critical_regressions, ''::text AS outcome, ''::text AS reason,
               knowledge_sha, coalesce(proposal_id::text,'') AS proposal_id, created_at FROM evaluation_runs
        WHERE workspace_id = $1
        UNION ALL
        SELECT coalesce(operation_id::text,proposal_id::text,''), 'publication',
               coalesce((results->1->>'Passed')::integer,0), coalesce((results->1->>'Failed')::integer,0),
               coalesce((results->1->>'CriticalRegressions')::integer,0),
               outcome,reason,git_sha,coalesce(proposal_id::text,''),created_at FROM publication_receipts
        WHERE workspace_id = $1
    ) summaries ORDER BY created_at DESC, id DESC LIMIT 50`

// Querier is the workspace-scoped database the reader uses.
type Querier interface {
	WithWorkspace(ctx context.Context, workspaceID string, fn func(context.Context, pgx.Tx) error) error
}

// Reader lists proposals and evaluations inside one workspace.
type Reader struct {
	DB Querier
}

// Proposals returns the proposal summary rows.
func (r Reader) Proposals(ctx context.Context, workspaceID string) ([]map[string]any, error) {
	out, err := r.query(ctx, workspaceID, ProposalsSQL)
	if err != nil {
		return out, fmt.Errorf("list proposal summaries: %w", err)
	}
	return out, nil
}

// Evaluations returns the evaluation summary rows.
func (r Reader) Evaluations(ctx context.Context, workspaceID string) ([]map[string]any, error) {
	out, err := r.query(ctx, workspaceID, EvaluationsSQL)
	if err != nil {
		return out, fmt.Errorf("list evaluation summaries: %w", err)
	}
	return out, nil
}

func (r Reader) query(ctx context.Context, workspaceID, sql string) ([]map[string]any, error) {
	var rowsOut []map[string]any
	err := r.DB.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		descs := rows.FieldDescriptions()
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				return err
			}
			item := make(map[string]any, len(descs))
			for i, desc := range descs {
				item[string(desc.Name)] = values[i]
			}
			rowsOut = append(rowsOut, item)
		}
		return rows.Err()
	})
	if rowsOut == nil {
		rowsOut = []map[string]any{}
	}
	return rowsOut, err
}
