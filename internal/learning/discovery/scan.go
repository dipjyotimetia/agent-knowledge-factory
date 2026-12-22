package discovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ScanResult reports one bounded Scan call. It carries counts only.
type ScanResult struct {
	EventsRead        int `json:"events_read"`
	RunsEvaluated     int `json:"runs_evaluated"`
	RunsSkipped       int `json:"runs_skipped"`
	SignalsAttached   int `json:"signals_attached"`
	CandidatesTouched int `json:"candidates_touched"`
	CandidatesCreated int `json:"candidates_created"`
	BecameEligible    int `json:"became_eligible"`
	// More is true when the call stopped at a bound and unread events or
	// unevaluated runs remain.
	More bool `json:"more"`
	// Cursor is the checkpoint after the call.
	Cursor string `json:"cursor"`
}

// add merges the figures of one committed page into r. More and Cursor are
// set by the caller.
func (r *ScanResult) add(page ScanResult) {
	r.EventsRead += page.EventsRead
	r.RunsEvaluated += page.RunsEvaluated
	r.RunsSkipped += page.RunsSkipped
	r.SignalsAttached += page.SignalsAttached
	r.CandidatesTouched += page.CandidatesTouched
	r.CandidatesCreated += page.CandidatesCreated
	r.BecameEligible += page.BecameEligible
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
	obs     []hookObs
}

// Maintainer is a feedback source with periodic upkeep. Scan calls Maintain
// before it reads the feedback stream.
type Maintainer interface {
	Maintain(ctx context.Context) error
}

type hookObs struct {
	hook Hook
	v    any
}

// hookOrder returns the hook kinds in a fixed order, so the work done in one
// transaction never depends on map iteration.
func (s *Service) hookOrder() []learning.Kind {
	return slices.Sorted(maps.Keys(s.Hooks))
}

// Scan reads the next bounded part of the experience stream and updates
// candidates. Each page is one transaction: candidates, signals, audit
// records and the checkpoint commit together or not at all, so a restart
// repeats at most one page and a repeated page is a no-op. The checkpoint
// only advances past events whose runs were fully evaluated.
func (s *Service) Scan(ctx context.Context) (res ScanResult, err error) {
	res, err = s.scanExperience(ctx)
	if err != nil {
		return res, err
	}
	// The experience page has committed, so AfterScan runs whatever the later
	// steps do. Their error, if any, takes precedence over its error.
	if s.AfterScan != nil {
		defer func() {
			if after := s.AfterScan(ctx); after != nil && err == nil {
				err = fmt.Errorf("after scan: %w", after)
			}
		}()
	}
	// Claim conflicts (knowledge lifecycle) become candidates on the same cadence as
	// experience. A page of conflicts is bounded and the call is idempotent.
	if _, cerr := s.ScanConflicts(ctx); cerr != nil && !errors.Is(cerr, ErrDisabled) {
		return res, fmt.Errorf("conflict scan: %w", cerr)
	}
	if s.Feedback == nil {
		return res, nil
	}
	if m, ok := s.Feedback.(Maintainer); ok {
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
	for range MaxPagesPerScan {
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
			if sig.OccurredAt.Before(now.Add(-s.Settings.WindowFor(sig.Kind))) {
				counters.add("signals_out_of_window", 1)
				continue
			}
			w.signals = append(w.signals, sig)
		}
		for _, kind := range s.hookOrder() {
			if v := s.Hooks[kind].Observe(run); v != nil {
				w.obs = append(w.obs, hookObs{hook: s.Hooks[kind], v: v})
			}
		}
	}

	next := cp
	truncated := false
	processedEvents := 0
	// page holds this page's figupage. It is merged into res only after the
	// transaction commits, so a rolled-back page reports nothing.
	var page ScanResult
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		page, truncated, processedEvents = ScanResult{}, false, 0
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
		changed := map[string]struct{}{}
		processed := len(events)
		processedEvents = processed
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
				processedEvents = processed
				break
			}
			page.RunsEvaluated++
			if w.skipped != "" {
				page.RunsSkipped++
				current.Counters["runs_skipped_"+w.skipped]++
				continue
			}
			for _, reason := range w.reasons {
				current.Counters["classified_"+string(reason)]++
			}
			for _, o := range w.obs {
				out, err := o.hook.Persist(ctx, tx, s.WorkspaceID, o.v, now)
				if err != nil {
					return err
				}
				for name, n := range out.Counters {
					current.Counters[name] += n
				}
				for _, sig := range out.Signatures {
					changed[sig] = struct{}{}
				}
			}
			for _, g := range groups {
				touched[g.Signature] = struct{}{}
				out, err := s.applyGroup(ctx, tx, g, now)
				if err != nil {
					return err
				}
				page.SignalsAttached += out.attached
				if out.created {
					page.CandidatesCreated++
					current.Counters["candidates_created"]++
				}
				if out.eligible {
					page.BecameEligible++
					current.Counters["candidates_eligible"]++
				}
				current.Counters["signals_attached"] += int64(out.attached)
				current.Counters["signals_ambiguous"] += int64(out.ambiguous)
			}
		}
		if err := s.reevaluateChanged(ctx, tx, changed, now, current.Counters); err != nil {
			return err
		}
		page.CandidatesTouched += len(touched)
		page.EventsRead += processed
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
	res.add(page)
	// Process counters (never durable figures): one per classified run, by
	// reason, for the runs this page evaluated.
	for _, id := range order {
		if w := work[id]; w.first < processedEvents && w.skipped == "" {
			for _, reason := range w.reasons {
				telemetry.DetectorSignals.Inc(string(reason))
			}
		}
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
	for range 8 {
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
	return "", errors.New("candidate window start collision")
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
	window := s.Settings.WindowFor(g.Kind)
	windowStart := now.Add(-window)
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
	ev := learning.Evaluate(g.Severity, inWindow, s.Settings.Threshold(g.Kind), s.Settings.MinActorsFor(g.Kind))
	if hook := s.Hooks[g.Kind]; hook != nil {
		ev, err = hook.Gate(ctx, tx, GateInput{Workspace: s.WorkspaceID, CandidateID: open.id, Group: g, Eval: ev,
			WasEligible: open.status != learning.StatusObserved, Now: now, Window: window, Threshold: s.Settings.Threshold(g.Kind)})
		if err != nil {
			return false, err
		}
	}
	first, last := all[0].OccurredAt, all[len(all)-1].OccurredAt
	actors := map[string]struct{}{}
	for _, sig := range all {
		actors[sig.ActorID] = struct{}{}
	}
	status := open.status
	becameEligible, withdrawn := false, false
	if status == learning.StatusObserved && ev.Eligible {
		status, becameEligible = learning.StatusEligible, true
	}
	if s.Hooks[g.Kind] != nil && status == learning.StatusEligible && !ev.Eligible {
		// A hook can take eligibility back before the candidate is linked, for
		// example when a counterexample arrives. A linked candidate keeps its
		// gap, and the hook records the new evidence beside it.
		status, withdrawn = learning.StatusObserved, true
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
	if withdrawn {
		if _, err := audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: GapActor, Action: "learning-candidate-withdrawn", ObjectType: "learning_candidate", ObjectID: open.id,
			Details: map[string]any{"kind": string(g.Kind), "reasons": ev.Reasons},
		}); err != nil {
			return false, err
		}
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
	if slices.Contains(reasons, reason) {
		return reasons
	}
	out := append(slices.Clone(reasons), reason)
	slices.Sort(out)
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

// reevaluateChanged re-evaluates the open candidate of every signature a hook
// changed, in signature order, after the whole page has been stored. A
// candidate a signal already touched is evaluated again, so evidence that came
// later in the page (a counterexample) is never missed.
func (s *Service) reevaluateChanged(ctx context.Context, tx pgx.Tx, changed map[string]struct{}, now time.Time, counters map[string]int64) error {
	sigs := slices.Sorted(maps.Keys(changed))
	for _, sig := range sigs {
		open, err := s.openCandidate(ctx, tx, sig)
		if err != nil {
			return err
		}
		if open == nil {
			continue
		}
		var g learning.Group
		var kind, reason, severity string
		err = tx.QueryRow(ctx, `SELECT kind, family, task_kind, failure_class, entity, observed_release, severity FROM learning_candidates
			WHERE workspace_id=$1 AND id=$2`, s.WorkspaceID, open.id).Scan(&kind, &g.Family, &g.TaskKind, &reason, &g.Entity, &g.Release, &severity)
		if err != nil {
			return err
		}
		g.Signature, g.Kind, g.Reason, g.Severity = sig, learning.Kind(kind), learning.Reason(reason), learning.Severity(severity)
		eligible, err := s.reevaluate(ctx, tx, open, g, now)
		if err != nil {
			return err
		}
		if eligible {
			counters["candidates_eligible"]++
		}
	}
	return nil
}

// Reevaluate re-runs the status rule of one open candidate against its stored
// evidence, for example after an operator resolved a counterexample that was
// blocking it. It changes nothing for a dismissed, expired or linked candidate
// beyond what the shared rule would, and serialises with scans.
func (s *Service) Reevaluate(ctx context.Context, id string) error {
	if err := s.ready(); err != nil {
		return err
	}
	if _, err := uuid.Parse(id); err != nil {
		return ErrNotFound
	}
	now := s.now()
	return s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-scan:"+s.WorkspaceID); err != nil {
			return err
		}
		var g learning.Group
		var kind, reason, severity, status string
		err := tx.QueryRow(ctx, `SELECT signature, kind, family, task_kind, failure_class, entity, observed_release, severity, status FROM learning_candidates
			WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, s.WorkspaceID, id).Scan(&g.Signature, &kind, &g.Family, &g.TaskKind, &reason, &g.Entity, &g.Release, &severity, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch learning.Status(status) {
		case learning.StatusObserved, learning.StatusEligible, learning.StatusLinked:
		default:
			return nil
		}
		g.Kind, g.Reason, g.Severity = learning.Kind(kind), learning.Reason(reason), learning.Severity(severity)
		_, err = s.reevaluate(ctx, tx, &openCandidate{id: id, status: learning.Status(status)}, g, now)
		return err
	})
}
