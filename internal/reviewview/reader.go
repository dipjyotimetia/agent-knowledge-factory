// Package reviewview reads proposal, evaluation, gap and evidence summaries.
// The API uses it so handlers do not embed that SQL or import the workflow
// package.
package reviewview

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ProposalsSQL lists recent proposals for a workspace. $1 is the workspace:
// every statement here names it as well as relying on row-level security.
// Each column carries the name of the ProposalSummary field it fills, so an
// expression such as coalesce() must have an alias.
const ProposalsSQL = `
		SELECT id::text AS id, decision, approval_status, coalesce(git_pr_url, '') AS git_pr_url
		FROM proposals WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50
	`

// EvaluationsSQL returns public evaluation and publication summaries. $1 is
// the workspace.
// Candidate UUIDs and per-case results stay private.
const EvaluationsSQL = `
    SELECT id, phase, passed, failed, critical_regressions, outcome, reason, knowledge_sha, proposal_id
    FROM (
        SELECT id::text AS id, phase, passed, failed, critical_regressions, ''::text AS outcome, ''::text AS reason,
               knowledge_sha, coalesce(proposal_id::text,'') AS proposal_id, created_at FROM evaluation_runs
        WHERE workspace_id = $1
        UNION ALL
        SELECT coalesce(operation_id::text,proposal_id::text,''), 'publication',
               coalesce((results->1->>'Passed')::integer,0), coalesce((results->1->>'Failed')::integer,0),
               coalesce((results->1->>'CriticalRegressions')::integer,0),
               outcome,reason,git_sha,coalesce(proposal_id::text,''),created_at FROM publication_receipts
        WHERE workspace_id = $1
    ) summaries ORDER BY created_at DESC, id DESC LIMIT 50`

// GapsSQL lists recent gap reports for a workspace. $1 is the workspace.
// Summaries are agent text: a view that shows them carries the untrusted
// marker.
const GapsSQL = `SELECT id::text AS id, state, summary FROM gap_reports
	WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50`

// EvidenceSQL lists recent evidence links for a workspace. $1 is the
// workspace.
const EvidenceSQL = `SELECT id::text AS id, classification, verification_state, location FROM evidence_links
	WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50`

// ProposalSummary is one row of the proposal list. git_pr_url is empty
// until the curator opens the pull request.
type ProposalSummary struct {
	ID             string `db:"id" json:"id"`
	Decision       string `db:"decision" json:"decision"`
	ApprovalStatus string `db:"approval_status" json:"approval_status"`
	GitPRURL       string `db:"git_pr_url" json:"git_pr_url"`
}

// EvaluationSummary is one evaluation run or publication receipt. Outcome
// and Reason are empty for an evaluation run; Phase is "publication" for a
// receipt.
type EvaluationSummary struct {
	ID                  string `db:"id" json:"id"`
	Phase               string `db:"phase" json:"phase"`
	Passed              int    `db:"passed" json:"passed"`
	Failed              int    `db:"failed" json:"failed"`
	CriticalRegressions int    `db:"critical_regressions" json:"critical_regressions"`
	Outcome             string `db:"outcome" json:"outcome"`
	Reason              string `db:"reason" json:"reason"`
	KnowledgeSHA        string `db:"knowledge_sha" json:"knowledge_sha"`
	ProposalID          string `db:"proposal_id" json:"proposal_id"`
}

// GapSummary is one gap report. Summary is untrusted agent text.
type GapSummary struct {
	ID      string `db:"id" json:"id"`
	State   string `db:"state" json:"state"`
	Summary string `db:"summary" json:"summary"`
}

// EvidenceSummary is one evidence link.
type EvidenceSummary struct {
	ID                string `db:"id" json:"id"`
	Classification    string `db:"classification" json:"classification"`
	VerificationState string `db:"verification_state" json:"verification_state"`
	Location          string `db:"location" json:"location"`
}

// Querier is the workspace-scoped database the reader uses.
type Querier interface {
	WithWorkspace(ctx context.Context, workspaceID string, fn func(context.Context, pgx.Tx) error) error
}

// Reader lists summaries inside one workspace.
type Reader struct {
	DB Querier
}

// Proposals returns the proposal summary rows.
func (r Reader) Proposals(ctx context.Context, workspaceID string) ([]ProposalSummary, error) {
	out, err := query[ProposalSummary](ctx, r.DB, workspaceID, ProposalsSQL)
	if err != nil {
		return out, fmt.Errorf("list proposal summaries: %w", err)
	}
	return out, nil
}

// Evaluations returns the evaluation summary rows.
func (r Reader) Evaluations(ctx context.Context, workspaceID string) ([]EvaluationSummary, error) {
	out, err := query[EvaluationSummary](ctx, r.DB, workspaceID, EvaluationsSQL)
	if err != nil {
		return out, fmt.Errorf("list evaluation summaries: %w", err)
	}
	return out, nil
}

// Gaps returns the gap summary rows.
func (r Reader) Gaps(ctx context.Context, workspaceID string) ([]GapSummary, error) {
	out, err := query[GapSummary](ctx, r.DB, workspaceID, GapsSQL)
	if err != nil {
		return out, fmt.Errorf("list gap summaries: %w", err)
	}
	return out, nil
}

// Evidence returns the evidence summary rows.
func (r Reader) Evidence(ctx context.Context, workspaceID string) ([]EvidenceSummary, error) {
	out, err := query[EvidenceSummary](ctx, r.DB, workspaceID, EvidenceSQL)
	if err != nil {
		return out, fmt.Errorf("list evidence summaries: %w", err)
	}
	return out, nil
}

// query scans each row into T by column name. A column with no matching
// field, or a field with no column, is an error rather than a silently
// renamed or missing key. The result is never nil, so it encodes as [].
func query[T any](ctx context.Context, db Querier, workspaceID, sql string) ([]T, error) {
	out := []T{}
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, workspaceID)
		if err != nil {
			return err
		}
		got, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
		if err != nil {
			return err
		}
		out = got
		return nil
	})
	if out == nil {
		out = []T{}
	}
	return out, err
}
