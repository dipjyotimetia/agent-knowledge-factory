package discovery

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ScanResult reports one bounded Scan call. It carries counts only.
type ScanResult struct {
	EventsRead        int
	RunsEvaluated     int
	RunsSkipped       int
	SignalsAttached   int
	CandidatesTouched int
	CandidatesCreated int
	BecameEligible    int
	// More is true when the call stopped at a bound and unread events or
	// unevaluated runs remain.
	More bool
	// Cursor is the checkpoint after the call.
	Cursor string
}

// counterSet accumulates low-cardinality work counters for the checkpoint.
type counterSet map[string]int64

func (c counterSet) add(name string, n int) {
	if n != 0 {
		c[name] += int64(n)
	}
}

type runWork struct {
	id      string
	first   int
	signals []learning.Signal
	reasons []learning.Reason
	skipped string
}

// Scan reads the next bounded part of the experience stream and updates
// candidates. Each page is one transaction: candidates, signals, audit
// records and the checkpoint commit together or not at all, so a restart
// repeats at most one page and a repeated page is a no-op. The checkpoint
// only advances past events whose runs were fully evaluated.
func (s *Service) Scan(ctx context.Context) (ScanResult, error) {
	res, err := s.scanExperience(ctx)
	if err != nil || s.Feedback == nil {
		return res, err
	}
	if m, ok := s.Feedback.(interface{ Maintain(context.Context) error }); ok {
		if err := m.Maintain(ctx); err != nil {
			return res, fmt.Errorf("feedback upkeep: %w", err)
		}
	}
	if err := s.scanFeedback(ctx, s.now(), &res); err != nil {
		return res, err
	}
	return res, nil
}

func (s *Service) scanExperience(ctx context.Context) (ScanResult, error) {
	var res ScanResult
	if err := s.ready(); err != nil {
		return res, err
	}
	if !s.Settings.Enabled {
		return res, ErrDisabled
	}
	now := s.now()
	cp, err := s.Checkpoint(ctx)
	if err != nil {
		return res, fmt.Errorf("load checkpoint: %w", err)
	}
	for page := 0; page < MaxPagesPerScan; page++ {
		events, err := s.Experience.ListEvents(ctx, s.WorkspaceID, cp.Cursor, 100, experience.EventFilter{})
		if err != nil {
			return res, fmt.Errorf("read events: %w", err)
		}
		if len(events) == 0 {
			res.Cursor = cp.Cursor.String()
			return res, nil
		}
		next, truncated, err := s.processPage(ctx, cp, events, now, &res)
		if err != nil {
			return res, err
		}
		cp = next
		res.Cursor = cp.Cursor.String()
		if truncated {
			res.More = true
			return res, nil
		}
		if len(events) < 100 {
			return res, nil
		}
	}
	res.More = true
	return res, nil
}

func (s *Service) processPage(ctx context.Context, cp Checkpoint, events []experience.StoredEvent, now time.Time, res *ScanResult) (Checkpoint, bool, error) {
	window := now.Add(-s.Settings.Window)
	var order []string
	work := map[string]*runWork{}
	for i, ev := range events {
		if _, ok := work[ev.RunID]; !ok {
			work[ev.RunID] = &runWork{id: ev.RunID, first: i}
			order = append(order, ev.RunID)
		}
	}
	counters := counterSet{}
	if s.Feedback != nil {
		// Store and classify the page's correction text first, so the
		// detectors below count only durable corrections.
		if _, err := s.Feedback.CorrectionClasses(ctx, events); err != nil {
			return cp, false, fmt.Errorf("ingest corrections: %w", err)
		}
	}
	for _, id := range order {
		w := work[id]
		run, skip, err := s.loadRun(ctx, id)
		if err != nil {
			return cp, false, fmt.Errorf("load run: %w", err)
		}
		if skip != "" {
			w.skipped = skip
			continue
		}
		if s.Feedback != nil {
			classes, err := s.Feedback.CorrectionClasses(ctx, run.Events)
			if err != nil {
				return cp, false, fmt.Errorf("classify corrections: %w", err)
			}
			run.Corrections = classes
		}
		w.reasons = learning.RunReasons(run)
		for _, sig := range learning.DetectAll(s.Detectors, run) {
			if sig.OccurredAt.Before(window) {
				counters.add("signals_out_of_window", 1)
				continue
			}
			w.signals = append(w.signals, sig)
		}
	}

	next := cp
	truncated := false
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		// Serialise scanners per workspace, then re-read: a second scanner that
		// moved the checkpoint wins, and this page is abandoned without a write.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-scan:"+s.WorkspaceID); err != nil {
			return err
		}
		current, err := s.loadCheckpoint(ctx, tx, true)
		if err != nil {
			return err
		}
		if !sameCursor(current.Cursor, cp.Cursor) {
			return ErrStaleCheckpoint
		}
		current.Counters = mergeCounters(current.Counters, counters)
		touched := map[string]struct{}{}
		processed := len(events)
		for _, id := range order {
			w := work[id]
			groups := learning.GroupBySignature(w.signals)
			fresh := 0
			for _, g := range groups {
				if _, ok := touched[g.Signature]; !ok {
					fresh++
				}
			}
			if len(touched) > 0 && len(touched)+fresh > s.Settings.MaxCandidates {
				// Stop before this run. Events before its first event are done.
				truncated, processed = true, w.first
				break
			}
			res.RunsEvaluated++
			if w.skipped != "" {
				res.RunsSkipped++
				current.Counters["runs_skipped_"+w.skipped]++
				continue
			}
			for _, reason := range w.reasons {
				current.Counters["classified_"+string(reason)]++
			}
			for _, g := range groups {
				touched[g.Signature] = struct{}{}
				out, err := s.applyGroup(ctx, tx, g, now)
				if err != nil {
					return err
				}
				res.SignalsAttached += out.attached
				if out.created {
					res.CandidatesCreated++
					current.Counters["candidates_created"]++
				}
				if out.eligible {
					res.BecameEligible++
					current.Counters["candidates_eligible"]++
				}
				current.Counters["signals_attached"] += int64(out.attached)
				current.Counters["signals_ambiguous"] += int64(out.ambiguous)
			}
		}
		res.CandidatesTouched += len(touched)
		res.EventsRead += processed
		if processed > 0 {
			current.Cursor = experience.EventCursor(events[processed-1])
		}
		current.Scans++
		current.EventsScanned += int64(processed)
		next = current
		if s.BeforeCommit != nil {
			if err := s.BeforeCommit(); err != nil {
				return err
			}
		}
		return s.saveCheckpoint(ctx, tx, current, now)
	})
	if err != nil {
		return cp, false, err
	}
	return next, truncated, nil
}

func mergeCounters(base map[string]int64, extra counterSet) map[string]int64 {
	if base == nil {
		base = map[string]int64{}
	}
	for k, v := range extra {
		base[k] += v
	}
	return base
}

// loadRun reads a run's summary and events through the experience boundary.
// A run whose content expired or that is too large is skipped, not an error.
func (s *Service) loadRun(ctx context.Context, runID string) (learning.Run, string, error) {
	sum, err := s.Experience.GetRun(ctx, s.WorkspaceID, runID, "")
	if err != nil {
		if errors.Is(err, experience.ErrNotFound) {
			return learning.Run{}, "expired", nil
		}
		return learning.Run{}, "", err
	}
	var events []experience.StoredEvent
	var after experience.Cursor
	for len(events) <= MaxRunEvents {
		page, err := s.Experience.ListEvents(ctx, s.WorkspaceID, after, 100, experience.EventFilter{RunID: runID})
		if err != nil {
			return learning.Run{}, "", err
		}
		events = append(events, page...)
		if len(page) < 100 {
			return learning.NewRun(sum, events), "", nil
		}
		after = experience.EventCursor(page[len(page)-1])
	}
	return learning.Run{}, "oversize", nil
}

type groupOutcome struct {
	attached  int
	ambiguous int
	created   bool
	eligible  bool
}

type openCandidate struct {
	id     string
	status learning.Status
}

// applyGroup attaches the new signals of one signature to its open candidate,
// creating it when none exists, then re-evaluates the candidate.
func (s *Service) applyGroup(ctx context.Context, tx pgx.Tx, g learning.Group, now time.Time) (groupOutcome, error) {
	var out groupOutcome
	ids := make([]string, len(g.Signals))
	for i, sig := range g.Signals {
		ids[i] = sig.EventID
	}
	known, err := s.knownSignals(ctx, tx, g.Signature, ids)
	if err != nil {
		return out, err
	}
	open, err := s.openCandidate(ctx, tx, g.Signature)
	if err != nil {
		return out, err
	}
	var fresh []learning.Signal
	for _, sig := range g.Signals {
		prev, ok := known[sig.EventID]
		switch {
		case !ok:
			fresh = append(fresh, sig)
		case open != nil && prev.candidate == open.id && prev.counted != sig.Counted:
			// A later event can make an earlier signal ambiguous. The flip is
			// applied so the evaluation always reflects the whole run.
			if _, err := tx.Exec(ctx, `UPDATE candidate_signals SET counted=$4 WHERE workspace_id=$1 AND candidate_id=$2 AND event_id=$3`,
				s.WorkspaceID, open.id, sig.EventID, sig.Counted); err != nil {
				return out, err
			}
		}
	}
	if len(fresh) == 0 && open == nil {
		return out, nil
	}
	if open == nil {
		id, err := s.createCandidate(ctx, tx, g, fresh, now)
		if err != nil {
			return out, err
		}
		open, out.created = &openCandidate{id: id, status: learning.StatusObserved}, true
	}
	room, err := s.signalRoom(ctx, tx, open.id)
	if err != nil {
		return out, err
	}
	for _, sig := range fresh {
		if room <= 0 {
			break
		}
		tag, err := tx.Exec(ctx, `INSERT INTO candidate_signals(workspace_id,candidate_id,event_id,detector_version,signature,run_id,actor_id,reason_code,counted,has_correction,release,occurred_at,created_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`,
			s.WorkspaceID, open.id, sig.EventID, learning.DetectorVersion, g.Signature, sig.RunID, sig.ActorID, string(sig.Reason),
			sig.Counted, sig.HasCorrection, sig.Release, sig.OccurredAt, now)
		if err != nil {
			return out, err
		}
		if tag.RowsAffected() == 1 {
			room--
			out.attached++
			if !sig.Counted {
				out.ambiguous++
			}
		}
	}
	eligible, err := s.reevaluate(ctx, tx, open, g, now)
	out.eligible = eligible
	return out, err
}

type knownSignal struct {
	candidate string
	counted   bool
}

func (s *Service) knownSignals(ctx context.Context, tx pgx.Tx, signature string, events []string) (map[string]knownSignal, error) {
	rows, err := tx.Query(ctx, `SELECT event_id::text, candidate_id::text, counted FROM candidate_signals
		WHERE workspace_id=$1 AND detector_version=$2 AND signature=$3 AND event_id = ANY($4::uuid[])`,
		s.WorkspaceID, learning.DetectorVersion, signature, events)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]knownSignal{}
	for rows.Next() {
		var event string
		var k knownSignal
		if err := rows.Scan(&event, &k.candidate, &k.counted); err != nil {
			return nil, err
		}
		out[event] = k
	}
	return out, rows.Err()
}

// openCandidate returns the newest candidate of the signature that can still
// take evidence. A dismissed or expired candidate never does, so the same
// signals cannot reopen it. Genuinely new evidence starts a linked successor.
func (s *Service) openCandidate(ctx context.Context, tx pgx.Tx, signature string) (*openCandidate, error) {
	var c openCandidate
	err := tx.QueryRow(ctx, `SELECT id::text, status FROM learning_candidates
		WHERE workspace_id=$1 AND detector_version=$2 AND signature=$3 AND status IN ('observed','eligible','linked')
		ORDER BY window_start DESC LIMIT 1 FOR UPDATE`, s.WorkspaceID, learning.DetectorVersion, signature).Scan(&c.id, &c.status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Service) signalRoom(ctx context.Context, tx pgx.Tx, candidate string) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM candidate_signals WHERE workspace_id=$1 AND candidate_id=$2`, s.WorkspaceID, candidate).Scan(&n)
	return MaxSignalsPerCandidate - n, err
}

// createCandidate inserts a candidate whose window starts at its earliest
// signal. The unique key (detector version, signature, window start) is
// resolved by moving the start forward a microsecond, which only happens when a
// successor starts at the same instant as a dismissed or expired predecessor.
func (s *Service) createCandidate(ctx context.Context, tx pgx.Tx, g learning.Group, fresh []learning.Signal, now time.Time) (string, error) {
	start := fresh[0].OccurredAt
	for _, sig := range fresh {
		if sig.OccurredAt.Before(start) {
			start = sig.OccurredAt
		}
	}
	start = start.UTC().Truncate(time.Microsecond)
	prior, err := s.priorCandidate(ctx, tx, g)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	for attempt := 0; attempt < 8; attempt++ {
		tag, err := tx.Exec(ctx, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,
			observed_release,window_start,first_seen,last_seen,severity,status,prior_candidate_id,created_at,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$11,$11,$12,'observed',NULLIF($13,'')::uuid,$14,$14)
			ON CONFLICT (workspace_id,detector_version,signature,window_start) DO NOTHING`,
			s.WorkspaceID, id, learning.DetectorVersion, string(g.Kind), g.Signature, g.Family, g.TaskKind, string(g.Reason), g.Entity,
			g.Release, start, string(g.Severity), prior, now)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 1 {
			return id, nil
		}
		start = start.Add(time.Microsecond)
	}
	return "", fmt.Errorf("candidate window start collision")
}

// priorCandidate links a new candidate to recurrence history: the newest
// earlier candidate of the same signature, else the newest of the same family
// at another release. Evidence is never shared between them.
func (s *Service) priorCandidate(ctx context.Context, tx pgx.Tx, g learning.Group) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM learning_candidates WHERE workspace_id=$1 AND detector_version=$2
		AND family=$3 ORDER BY (signature=$4) DESC, created_at DESC, id DESC LIMIT 1`,
		s.WorkspaceID, learning.DetectorVersion, g.Family, g.Signature).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// reevaluate recomputes a candidate from its stored signals inside the rolling
// window and applies the status rule. Eligibility is a recorded decision: once
// eligible a candidate stays eligible until it is linked, dismissed or expires.
func (s *Service) reevaluate(ctx context.Context, tx pgx.Tx, open *openCandidate, g learning.Group, now time.Time) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT event_id::text, run_id, actor_id, reason_code, counted, has_correction, release, occurred_at
		FROM candidate_signals WHERE workspace_id=$1 AND candidate_id=$2 ORDER BY occurred_at, event_id`, s.WorkspaceID, open.id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var all, inWindow []learning.Signal
	windowStart := now.Add(-s.Settings.Window)
	for rows.Next() {
		var sig learning.Signal
		var reason string
		if err := rows.Scan(&sig.EventID, &sig.RunID, &sig.ActorID, &reason, &sig.Counted, &sig.HasCorrection, &sig.Release, &sig.OccurredAt); err != nil {
			return false, err
		}
		sig.Reason, sig.OccurredAt = learning.Reason(reason), sig.OccurredAt.UTC()
		all = append(all, sig)
		if !sig.OccurredAt.Before(windowStart) {
			inWindow = append(inWindow, sig)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	if len(all) == 0 {
		return false, nil
	}
	minActors := s.Settings.MinActors
	if g.Kind == learning.KindDrift {
		minActors = 1
	}
	ev := learning.Evaluate(g.Severity, inWindow, s.Settings.Threshold(g.Kind), minActors)
	first, last := all[0].OccurredAt, all[len(all)-1].OccurredAt
	actors := map[string]struct{}{}
	for _, sig := range all {
		actors[sig.ActorID] = struct{}{}
	}
	status := open.status
	becameEligible := false
	if status == learning.StatusObserved && ev.Eligible {
		status, becameEligible = learning.StatusEligible, true
	}
	if status != learning.StatusObserved {
		// Reasons keep the decision that made the candidate eligible, even when
		// older signals have since left the rolling window.
		ev.Reasons = withReason(dropReasons(ev.Reasons, string(learning.ReasonBelowThreshold), string(learning.ReasonFewActors)),
			string(learning.ReasonThresholdMet))
	}
	if _, err := tx.Exec(ctx, `UPDATE learning_candidates SET first_seen=$3,last_seen=$4,distinct_run_count=$5,distinct_actor_count=$6,
		correction_run_count=$7,signal_count=$8,score=$9,reason_codes=$10,status=$11,
		eligible_at=CASE WHEN $12 THEN $13 ELSE eligible_at END,updated_at=$13 WHERE workspace_id=$1 AND id=$2`,
		s.WorkspaceID, open.id, first, last, ev.DistinctRuns, ev.DistinctActors, ev.CorrectionRuns, len(all), ev.Score, ev.Reasons,
		string(status), becameEligible, now); err != nil {
		return false, err
	}
	if becameEligible {
		_, err = audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: GapActor, Action: "learning-candidate-eligible", ObjectType: "learning_candidate", ObjectID: open.id,
			Details: map[string]any{
				"kind": string(g.Kind), "reason": string(g.Reason), "distinct_runs": ev.DistinctRuns,
				"distinct_actors": ev.DistinctActors, "score": ev.Score, "detector_version": learning.DetectorVersion,
			},
		})
	}
	return becameEligible, err
}

func withReason(reasons []string, reason string) []string {
	for _, r := range reasons {
		if r == reason {
			return reasons
		}
	}
	out := append(append([]string{}, reasons...), reason)
	sort.Strings(out)
	return out
}

func dropReasons(reasons []string, drop ...string) []string {
	out := make([]string, 0, len(reasons))
next:
	for _, r := range reasons {
		for _, d := range drop {
			if r == d {
				continue next
			}
		}
		out = append(out, r)
	}
	return out
}
