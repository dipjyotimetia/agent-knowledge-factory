package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ExpireBatch bounds how many candidates one Expire call retires.
const ExpireBatch = 100

// ExpireResult reports one Expire call.
type ExpireResult struct {
	Expired int
	// More is true when the batch bound was hit.
	More bool
}

// Expire retires observed and eligible candidates whose newest signal is older
// than the rolling window plus the grace period. A candidate with a gap link is
// never expired: it is the receipt for that gap. Each expiry is audited, and
// the expired candidate keeps its signals, so the same events cannot reopen it.
func (s *Service) Expire(ctx context.Context) (ExpireResult, error) {
	var res ExpireResult
	if err := s.ready(); err != nil {
		return res, err
	}
	if !s.Settings.Enabled {
		return res, ErrDisabled
	}
	now := s.now()
	cutoff := now.Add(-s.Settings.Window - s.Settings.Grace)
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		// A kind with its own window (procedure mining) expires on its own cutoff.
		var overrideKinds []string
		var overrideCutoffs []time.Time
		for kind := range s.Settings.KindWindows {
			overrideKinds = append(overrideKinds, string(kind))
		}
		slices.Sort(overrideKinds)
		for _, kind := range overrideKinds {
			overrideCutoffs = append(overrideCutoffs, now.Add(-s.Settings.WindowFor(learning.Kind(kind))-s.Settings.Grace))
		}
		rows, err := tx.Query(ctx, `SELECT id::text, status, kind, distinct_run_count FROM learning_candidates c
			WHERE workspace_id=$1 AND status IN ('observed','eligible')
			AND last_seen < coalesce((SELECT o.cutoff FROM unnest($4::text[], $5::timestamptz[]) AS o(kind, cutoff) WHERE o.kind = c.kind), $2)
			AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))
			ORDER BY last_seen, id LIMIT $3 FOR UPDATE`, s.WorkspaceID, cutoff, ExpireBatch+1, overrideKinds, overrideCutoffs)
		if err != nil {
			return err
		}
		type row struct {
			id, status, kind string
			runs             int
		}
		var picked []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.status, &r.kind, &r.runs); err != nil {
				rows.Close()
				return err
			}
			picked = append(picked, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(picked) > ExpireBatch {
			picked, res.More = picked[:ExpireBatch], true
		}
		for _, r := range picked {
			if _, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='expired', expired_at=$3, updated_at=$3,
				reason_codes = array_append(array_remove(reason_codes, 'window_elapsed'), 'window_elapsed') WHERE workspace_id=$1 AND id=$2`,
				s.WorkspaceID, r.id, now); err != nil {
				return err
			}
			if _, err := audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
				Actor: GapActor, Action: "learning-candidate-expired", ObjectType: "learning_candidate", ObjectID: r.id,
				Details: map[string]any{"from": r.status, "kind": r.kind, "distinct_runs": r.runs, "reason": string(learning.ReasonNotInWindow)},
			}); err != nil {
				return err
			}
			res.Expired++
		}
		for _, kind := range s.hookOrder() {
			if err := s.Hooks[kind].Maintain(ctx, tx, s.WorkspaceID, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ExpireResult{}, fmt.Errorf("expire candidates: %w", err) // rolled back: nothing changed
	}
	return res, nil
}

// DismissReasons are the stable codes an operator may record.
func DismissReasons() []string {
	return []string{"duplicate", "expected-behaviour", "infrastructure", "known-issue", "not-actionable", "other", "out-of-scope"}
}

func validDismissReason(code string) bool {
	return slices.Contains(DismissReasons(), code)
}

// Dismiss records an operator decision that a candidate is not worth a gap.
// The database trigger refuses the status change on any connection without
// the operator role, so the runtime role cannot dismiss. Only observed and
// eligible candidates can be dismissed. A dismissed candidate is terminal: the
// same signals never reopen it, and genuinely new evidence starts a successor.
func (s *Service) Dismiss(ctx context.Context, id, operator, reason, note string) error {
	if err := s.ready(); err != nil {
		return err
	}
	if _, err := uuid.Parse(id); err != nil {
		return ErrNotFound
	}
	if !domain.ValidOperatorID(operator) || !validDismissReason(reason) || len(note) > 200 {
		return ErrInvalidInput
	}
	for _, r := range note {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return ErrInvalidInput
		}
	}
	if note != "" && (len(policy.ScanSecrets("note", note)) != 0 || policy.Redact(note) != note) {
		return ErrInvalidInput
	}
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		var status, kind string
		err := tx.QueryRow(ctx, `SELECT status, kind FROM learning_candidates WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, s.WorkspaceID, id).Scan(&status, &kind)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != string(learning.StatusObserved) && status != string(learning.StatusEligible) {
			return ErrNotDismissable
		}
		if _, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='dismissed', dismissed_at=$3, dismissed_by=$4,
			dismiss_reason_code=$5, dismiss_note=NULLIF($6,''), updated_at=$3 WHERE workspace_id=$1 AND id=$2`,
			s.WorkspaceID, id, now, operator, reason, note); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: operator, Action: "learning-candidate-dismissed", ObjectType: "learning_candidate", ObjectID: id,
			Details: map[string]any{"from": status, "kind": kind, "reason": reason, "note_present": note != ""},
		})
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		return ErrOperatorRequired
	}
	if err != nil {
		return fmt.Errorf("dismiss candidate: %w", err)
	}
	return nil
}

// Status is the operator view of the detector. Counts come from stored rows,
// so they survive restarts, and none has a run, actor or payload label.
type Status struct {
	Enabled         bool             `json:"enabled"`
	Cursor          string           `json:"cursor"`
	Scans           int64            `json:"scans"`
	EventsScanned   int64            `json:"events_scanned"`
	LastScanAt      *time.Time       `json:"last_scan_at,omitempty"`
	BacklogEvents   int64            `json:"backlog_events"`
	LagSeconds      int64            `json:"detector_lag_seconds"`
	Candidates      map[string]int64 `json:"candidates_by_status"`
	CandidatesKind  map[string]int64 `json:"candidates_by_kind"`
	EligibleBacklog int64            `json:"eligible_backlog"`
	Links           map[string]int64 `json:"links_by_state"`
	GapsLast24h     int64            `json:"gaps_last_24h"`
	QuotaRemaining  int64            `json:"quota_remaining"`
	// Counters are cumulative work counters. classified_* separates knowledge
	// reasons (retrieval_empty, stale_ref, check_failed, human_correction) from
	// non-knowledge ones (tool_infra, outcome_unknown). A run that is touched
	// again is classified again, so these measure work, not unique runs.
	Counters map[string]int64 `json:"counters"`
}

// Status reports checkpoint position, lag, candidate outcomes and quota.
func (s *Service) Status(ctx context.Context) (Status, error) {
	var st Status
	if err := s.ready(); err != nil {
		return st, err
	}
	now := s.now()
	cp, err := s.Checkpoint(ctx)
	if err != nil {
		return st, err
	}
	st = Status{
		Enabled: s.Settings.Enabled, Cursor: cp.Cursor.String(), Scans: cp.Scans, EventsScanned: cp.EventsScanned,
		LastScanAt: cp.LastScanAt, Counters: cp.Counters,
		Candidates: map[string]int64{}, CandidatesKind: map[string]int64{}, Links: map[string]int64{},
	}
	for _, status := range []learning.Status{learning.StatusObserved, learning.StatusEligible, learning.StatusLinked, learning.StatusDismissed, learning.StatusExpired} {
		st.Candidates[string(status)] = 0
	}
	backlog, err := s.Experience.Backlog(ctx, s.WorkspaceID, cp.Cursor)
	if err != nil {
		return st, err
	}
	st.BacklogEvents = backlog.Events
	if backlog.OldestReceived != nil {
		st.LagSeconds = max(int64(now.Sub(*backlog.OldestReceived).Seconds()), 0)
	}
	err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		for _, c := range []struct {
			query string
			into  map[string]int64
		}{
			{`SELECT status, count(*) FROM learning_candidates WHERE workspace_id=$1 GROUP BY status`, st.Candidates},
			{`SELECT kind, count(*) FROM learning_candidates WHERE workspace_id=$1 GROUP BY kind`, st.CandidatesKind},
			{`SELECT state, count(*) FROM candidate_gap_links WHERE workspace_id=$1 GROUP BY state`, st.Links},
		} {
			if err := countInto(ctx, tx, c.query, s.WorkspaceID, c.into); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return st, fmt.Errorf("count candidates and links: %w", err)
	}
	backlogGaps, remaining, err := s.backlog(ctx)
	if err != nil {
		return st, err
	}
	st.EligibleBacklog, st.QuotaRemaining = int64(backlogGaps), int64(remaining)
	st.GapsLast24h = int64(s.Settings.MaxNewGaps - remaining)
	return st, nil
}

// ParseFilter builds a ListFilter from query values.
func ParseFilter(status, kind string) (ListFilter, error) {
	f := ListFilter{Status: learning.Status(status), Kind: learning.Kind(kind)}
	if !f.Valid() {
		return ListFilter{}, ErrInvalidInput
	}
	return f, nil
}

// countInto runs a "key, count" query and stores each row in into.
func countInto(ctx context.Context, tx pgx.Tx, query, workspace string, into map[string]int64) error {
	rows, err := tx.Query(ctx, query, workspace)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int64
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		into[key] = n
	}
	return rows.Err()
}
