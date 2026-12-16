package discovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// View is a candidate with its gap link, as served to curators and operators.
// It is metadata: identifiers, enumerated reasons and counts. It never holds
// run text, correction text or a raw event.
type View struct {
	learning.Candidate
	GapID         string     `json:"gap_id,omitempty"`
	LinkState     string     `json:"link_state,omitempty"`
	RecurrenceOf  string     `json:"recurrence_of,omitempty"`
	DismissReason string     `json:"dismiss_reason_code,omitempty"`
	DismissedAt   *time.Time `json:"dismissed_at,omitempty"`
	DismissedBy   string     `json:"dismissed_by,omitempty"`
	EligibleAt    *time.Time `json:"eligible_at,omitempty"`
	ExpiredAt     *time.Time `json:"expired_at,omitempty"`
}

// Detail adds the evidencing events of a candidate.
type Detail struct {
	View
	Signals []SignalView `json:"signals"`
	// Extension is kind-specific metadata from a Hook (procedure mining procedure
	// support, counterexamples and synthesis receipt). It holds no run text.
	Extension any `json:"extension,omitempty"`
	// Drift is set for a drift candidate: the digests and versions of the
	// source changes behind it. It carries no source content.
	Drift []DriftView `json:"drift,omitempty"`
}

// SignalView is one evidencing event. It names the run and event so a curator
// can inspect them through the experience API. It carries no content.
type SignalView struct {
	EventID    string    `json:"event_id"`
	RunID      string    `json:"run_id"`
	Reason     string    `json:"reason_code"`
	Counted    bool      `json:"counted"`
	Release    string    `json:"release"`
	OccurredAt time.Time `json:"occurred_at"`
}

// ListFilter narrows List. Empty fields match everything.
type ListFilter struct {
	Status learning.Status
	Kind   learning.Kind
}

// Valid reports whether the filter names only known values.
func (f ListFilter) Valid() bool {
	return (f.Status == "" || f.Status.Valid()) && (f.Kind == "" || f.Kind.Valid())
}

const viewColumns = `c.id::text, c.detector_version, c.kind, c.signature, c.family, c.task_kind, c.failure_class, c.entity, c.observed_release,
	c.window_start, c.first_seen, c.last_seen, c.distinct_run_count, c.distinct_actor_count, c.correction_run_count, c.signal_count,
	c.severity, c.score, c.status, c.reason_codes, coalesce(c.prior_candidate_id::text,''), c.created_at, c.updated_at,
	coalesce(l.gap_id::text,''), coalesce(l.state,''), coalesce(l.recurrence_of::text,''), coalesce(c.dismiss_reason_code,''),
	c.dismissed_at, coalesce(c.dismissed_by,''), c.eligible_at, c.expired_at`

const viewFrom = ` FROM learning_candidates c LEFT JOIN candidate_gap_links l ON (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id)`

func scanView(row pgx.Row, workspace string) (View, error) {
	var v View
	var kind, class, severity, status string
	err := row.Scan(&v.ID, &v.DetectorVersion, &kind, &v.Signature, &v.Family, &v.Scope, &class, &v.Entity, &v.ObservedRelease,
		&v.WindowStart, &v.FirstSeen, &v.LastSeen, &v.DistinctRunCount, &v.DistinctActors, &v.CorrectionRuns, &v.SignalCount,
		&severity, &v.Score, &status, &v.ReasonCodes, &v.PriorCandidateID, &v.CreatedAt, &v.UpdatedAt,
		&v.GapID, &v.LinkState, &v.RecurrenceOf, &v.DismissReason, &v.DismissedAt, &v.DismissedBy, &v.EligibleAt, &v.ExpiredAt)
	if err != nil {
		return View{}, err
	}
	v.WorkspaceID, v.Kind, v.FailureClass, v.Severity, v.Status = workspace, learning.Kind(kind), learning.Reason(class), learning.Severity(severity), learning.Status(status)
	for _, t := range []*time.Time{&v.WindowStart, &v.FirstSeen, &v.LastSeen, &v.CreatedAt, &v.UpdatedAt} {
		*t = t.UTC()
	}
	for _, t := range []**time.Time{&v.DismissedAt, &v.EligibleAt, &v.ExpiredAt} {
		if *t != nil {
			u := (**t).UTC()
			*t = &u
		}
	}
	if v.ReasonCodes == nil {
		v.ReasonCodes = []string{}
	}
	v.Label()
	return v, nil
}

// List pages candidates by (created_at, id), at most 100 per page.
func (s *Service) List(ctx context.Context, f ListFilter, after experience.Cursor, limit int) ([]View, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !f.Valid() {
		return nil, ErrInvalidInput
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	at, id := after.At.UTC(), after.ID
	if after.IsZero() {
		at, id = time.Unix(0, 0).UTC(), uuid.Nil.String()
	}
	var out []View
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+viewColumns+viewFrom+`
			WHERE c.workspace_id=$1 AND (c.created_at, c.id) > ($2, $3::uuid) AND ($4='' OR c.status=$4) AND ($5='' OR c.kind=$5)
			ORDER BY c.created_at, c.id LIMIT $6`, s.WorkspaceID, at, id, string(f.Status), string(f.Kind), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			v, err := scanView(rows, s.WorkspaceID)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list candidates: %w", err)
	}
	return out, nil
}

// ViewCursor returns the list position of v.
func ViewCursor(v View) experience.Cursor { return experience.Cursor{At: v.CreatedAt, ID: v.ID} }

// Get reads one candidate and its evidencing events. Another workspace's
// candidate is indistinguishable from a missing one.
func (s *Service) Get(ctx context.Context, id string) (Detail, error) {
	if err := s.ready(); err != nil {
		return Detail{}, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return Detail{}, ErrNotFound
	}
	var d Detail
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		v, err := scanView(tx.QueryRow(ctx, `SELECT `+viewColumns+viewFrom+` WHERE c.workspace_id=$1 AND c.id=$2`, s.WorkspaceID, id), s.WorkspaceID)
		if err != nil {
			return err
		}
		d.View = v
		rows, err := tx.Query(ctx, `SELECT event_id::text, run_id, reason_code, counted, release, occurred_at FROM candidate_signals
			WHERE workspace_id=$1 AND candidate_id=$2 ORDER BY occurred_at, event_id LIMIT 100`, s.WorkspaceID, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		d.Signals = []SignalView{}
		for rows.Next() {
			var sv SignalView
			if err := rows.Scan(&sv.EventID, &sv.RunID, &sv.Reason, &sv.Counted, &sv.Release, &sv.OccurredAt); err != nil {
				return err
			}
			sv.OccurredAt = sv.OccurredAt.UTC()
			d.Signals = append(d.Signals, sv)
			d.SignalIDs = append(d.SignalIDs, sv.EventID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if hook := s.Hooks[d.Kind]; hook != nil {
			if d.Extension, err = hook.Detail(ctx, tx, s.WorkspaceID, id); err != nil {
				return err
			}
		}
		if d.Kind == learning.KindDrift {
			d.Drift, err = driftDetails(ctx, tx, s.WorkspaceID, id)
		}
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Detail{}, ErrNotFound
	}
	if err != nil {
		return d, fmt.Errorf("get candidate: %w", err)
	}
	return d, nil
}

func (s *Service) getCandidate(ctx context.Context, id string) (learning.Candidate, error) {
	d, err := s.Get(ctx, id)
	if err != nil {
		return learning.Candidate{}, fmt.Errorf("candidate %s: %w", id, err)
	}
	return d.Candidate, nil
}
