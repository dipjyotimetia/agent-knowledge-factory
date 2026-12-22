// Package reviewview reads proposal, evaluation, gap and evidence summaries.
// The API uses it so handlers do not embed that SQL or import the workflow
// package.
package reviewview

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ProposalsSQL pages the proposals of a workspace, newest first. $1 is the
// workspace: every statement here names it as well as relying on row-level
// security. $2 and $3 are the position the page starts after ($2 null for the
// first page) and $4 is the row limit. Each column carries the name of the
// ProposalSummary field it fills, so an expression such as coalesce() must
// have an alias.
const ProposalsSQL = `
		SELECT id::text AS id, decision, approval_status, coalesce(git_pr_url, '') AS git_pr_url, created_at
		FROM proposals WHERE workspace_id = $1
		  AND ($2::timestamptz IS NULL OR (created_at, id) < ($2::timestamptz, $3::uuid))
		ORDER BY created_at DESC, id DESC LIMIT $4
	`

// EvaluationsSQL pages public evaluation and publication summaries, newest
// first, with the parameters of ProposalsSQL.
// Candidate UUIDs and per-case results stay private. A receipt's id is that of
// its operation or proposal and need not be unique, so a page is ordered by
// page_key, which for a receipt is a digest of the candidate UUID.
const EvaluationsSQL = `
    SELECT id, phase, passed, failed, critical_regressions, outcome, reason, knowledge_sha, proposal_id, created_at, page_key::text AS page_key
    FROM (
        SELECT id::text AS id, phase, passed, failed, critical_regressions, ''::text AS outcome, ''::text AS reason,
               knowledge_sha, coalesce(proposal_id::text,'') AS proposal_id, created_at, id AS page_key FROM evaluation_runs
        WHERE workspace_id = $1
        UNION ALL
        SELECT coalesce(operation_id::text,proposal_id::text,''), 'publication',
               coalesce((results->1->>'Passed')::integer,0), coalesce((results->1->>'Failed')::integer,0),
               coalesce((results->1->>'CriticalRegressions')::integer,0),
               outcome,reason,git_sha,coalesce(proposal_id::text,''),created_at, md5(candidate_id::text)::uuid FROM publication_receipts
        WHERE workspace_id = $1
    ) summaries
    WHERE ($2::timestamptz IS NULL OR (created_at, page_key) < ($2::timestamptz, $3::uuid))
    ORDER BY created_at DESC, page_key DESC LIMIT $4`

// DefaultPage and MaxPage bound a page of proposals or evaluations.
const (
	DefaultPage = 50
	MaxPage     = 100
)

// ErrInvalidCursor means a cursor does not name a position in the list.
var ErrInvalidCursor = errors.New("invalid review list cursor")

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

	CreatedAt time.Time `db:"created_at" json:"created_at"`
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

	CreatedAt time.Time `db:"created_at" json:"created_at"`
	// PageKey orders rows of the same instant. It is not sent.
	PageKey string `db:"page_key" json:"-"`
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

// Proposals returns a page of at most limit proposal summaries after the
// cursor, newest first, and the cursor of the next page (zero on the last).
func (r Reader) Proposals(ctx context.Context, workspaceID string, after experience.Cursor, limit int) ([]ProposalSummary, experience.Cursor, error) {
	rows, next, err := page(ctx, r.DB, workspaceID, ProposalsSQL, after, limit, func(p ProposalSummary) experience.Cursor {
		return experience.Cursor{At: p.CreatedAt, ID: p.ID}
	})
	if err != nil {
		return nil, next, fmt.Errorf("list proposal summaries: %w", err)
	}
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.UTC()
	}
	return rows, next, nil
}

// Evaluations returns a page of evaluation summaries, as Proposals does.
func (r Reader) Evaluations(ctx context.Context, workspaceID string, after experience.Cursor, limit int) ([]EvaluationSummary, experience.Cursor, error) {
	rows, next, err := page(ctx, r.DB, workspaceID, EvaluationsSQL, after, limit, func(e EvaluationSummary) experience.Cursor {
		return experience.Cursor{At: e.CreatedAt, ID: e.PageKey}
	})
	if err != nil {
		return nil, next, fmt.Errorf("list evaluation summaries: %w", err)
	}
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.UTC()
	}
	return rows, next, nil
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

// page reads one row more than limit to learn whether another page follows.
func page[T any](ctx context.Context, db Querier, workspaceID, sql string, after experience.Cursor, limit int, position func(T) experience.Cursor) ([]T, experience.Cursor, error) {
	if limit < 1 || limit > MaxPage {
		limit = DefaultPage
	}
	var at *time.Time
	id := uuid.Nil.String()
	if !after.IsZero() {
		if parsed, err := uuid.Parse(after.ID); err != nil || parsed.String() != after.ID {
			return nil, experience.Cursor{}, ErrInvalidCursor
		}
		at, id = &after.At, after.ID
	}
	rows, err := query[T](ctx, db, workspaceID, sql, at, id, limit+1)
	if err != nil || len(rows) <= limit {
		return rows, experience.Cursor{}, err
	}
	rows = rows[:limit]
	return rows, position(rows[limit-1]), nil
}

// query scans each row into T by column name. A column with no matching
// field, or a field with no column, is an error rather than a silently
// renamed or missing key. The result is never nil, so it encodes as [].
func query[T any](ctx context.Context, db Querier, workspaceID, sql string, args ...any) ([]T, error) {
	out := []T{}
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, append([]any{workspaceID}, args...)...)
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
