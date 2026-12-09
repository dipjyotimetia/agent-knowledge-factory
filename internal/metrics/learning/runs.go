package learning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
)

// runCounts are the counts of one cohort of completed runs. Every count is of
// distinct runs: experience_run_summaries has one row per (workspace, run), and
// events that were duplicated or retried were collapsed when they were stored.
type runCounts struct {
	Key string
	// Late are completed runs in the window with an event received after as_of.
	Late int64
	// Completed are the runs usable at as_of.
	Completed int64
	Conflicts int64
	Cancelled int64
	Unknown   int64
	// Unverified have a known outcome that no independent check supports.
	Unverified   int64
	IndepSuccess int64
	IndepFailure int64
	// Known have a success or failure outcome, from any source.
	Known            int64
	RecurringFailed  int64
	Corrected        int64
	CorrectionRuns   int64
	CorrectionEvents int64
	Eligible         int64
	FlagRuns         int64
	CaughtRuns       int64
	WithRevision     int64
	WithTaskKind     int64
}

// runCohortSQL is the one statement behind the three run-based metrics. The
// key expression is chosen from a fixed list and never from input. Workspace,
// window, cutoff and filters are bound parameters.
//
// Window semantics: the event time of run.completed (completed_at) is in
// [from, to). Cutoff semantics: a run whose last event was received after as_of
// is late and is excluded and counted.
const runCohortSQL = `
WITH runs AS (
    SELECT r.workspace_id, r.run_id, r.outcome, r.outcome_source, r.completion_conflict, r.corrections, r.active_revision,
           coalesce(nullif(r.task_kind,''),'unknown') AS task_kind,
           r.last_received_at > $4 AS late,
           EXISTS (SELECT 1 FROM experience_events e
                    WHERE e.workspace_id = r.workspace_id AND e.run_id = r.run_id AND e.actor_id = r.actor_id
                      AND e.event_type = 'human.flagged') AS has_flag
      FROM experience_run_summaries r
     WHERE r.workspace_id = $1 AND r.status = 'completed'
       AND r.completed_at >= $2 AND r.completed_at < $3
       AND ($5::text = '' OR coalesce(nullif(r.task_kind,''),'unknown') = $5)
       AND ($6::text = '' OR r.active_revision = $6)
), flagged AS (
    SELECT r.*,
           CASE WHEN NOT r.late AND NOT r.completion_conflict AND r.outcome = 'failure' THEN EXISTS (
                SELECT 1 FROM candidate_signals s
                  JOIN learning_candidates c ON c.workspace_id = s.workspace_id AND c.id = s.candidate_id
                 WHERE s.workspace_id = r.workspace_id AND s.run_id = r.run_id AND s.counted
                   AND c.kind = 'recurring-knowledge-failure' AND c.status <> 'dismissed'
                   AND c.eligible_at IS NOT NULL AND c.eligible_at <= $4)
                ELSE false END AS recurring,
           CASE WHEN NOT r.late AND NOT r.completion_conflict THEN EXISTS (
                SELECT 1 FROM feedback f
                  JOIN feedback_current fc ON fc.workspace_id = f.workspace_id AND fc.feedback_id = f.id
                 WHERE f.workspace_id = r.workspace_id AND f.agent_run_id = r.run_id AND f.channel = 'experience'
                   AND f.created_at <= $4
                   AND fc.kind IN ('domain-correction','procedure-correction','data-access-correction')
                   AND fc.status IN ('classified','linked'))
                ELSE false END AS corrected
      FROM runs r
)
SELECT %s AS k,
       count(*) FILTER (WHERE late),
       count(*) FILTER (WHERE NOT late),
       count(*) FILTER (WHERE NOT late AND completion_conflict),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome = 'cancelled'),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome = 'unknown'),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome IN ('success','failure') AND outcome_source <> 'independent_check'),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome = 'success' AND outcome_source = 'independent_check'),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome = 'failure' AND outcome_source = 'independent_check'),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND outcome IN ('success','failure')),
       count(*) FILTER (WHERE recurring),
       count(*) FILTER (WHERE corrected),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND corrections > 0),
       coalesce(sum(corrections) FILTER (WHERE NOT late AND NOT completion_conflict), 0)::bigint,
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND has_flag),
       count(*) FILTER (WHERE NOT late AND NOT completion_conflict AND corrections > 0 AND has_flag),
       count(*) FILTER (WHERE NOT late AND active_revision <> 'unknown'),
       count(*) FILTER (WHERE NOT late AND task_kind <> 'unknown')
  FROM flagged
 GROUP BY k ORDER BY k LIMIT %d`

// groupKeys are the only expressions a breakdown may group by.
var groupKeys = map[string]string{"": "''::text", ByTaskKind: "task_kind", ByRelease: "active_revision"}

func (s *Service) runCohort(ctx context.Context, q *conn, w *window, by string) ([]runCounts, error) {
	key, ok := groupKeys[by]
	if !ok {
		return nil, errors.New("unknown breakdown")
	}
	rows, err := q.rows(ctx, fmt.Sprintf(runCohortSQL, key, maxGroups+1), w.ws, w.from, w.to, w.asOf, w.task, w.release)
	if err != nil {
		return nil, fmt.Errorf("run cohorts: %w", err)
	}
	defer rows.Close()
	var out []runCounts
	for rows.Next() {
		var c runCounts
		if err := rows.Scan(&c.Key, &c.Late, &c.Completed, &c.Conflicts, &c.Cancelled, &c.Unknown, &c.Unverified, &c.IndepSuccess, &c.IndepFailure,
			&c.Known, &c.RecurringFailed, &c.Corrected, &c.CorrectionRuns, &c.CorrectionEvents, &c.Eligible, &c.FlagRuns, &c.CaughtRuns, &c.WithRevision, &c.WithTaskKind); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type runResults struct {
	taskSuccess, recurring, correction Metric
}

func sumRuns(groups []runCounts) runCounts {
	var t runCounts
	for _, c := range groups {
		t.Late += c.Late
		t.Completed += c.Completed
		t.Conflicts += c.Conflicts
		t.Cancelled += c.Cancelled
		t.Unknown += c.Unknown
		t.Unverified += c.Unverified
		t.IndepSuccess += c.IndepSuccess
		t.IndepFailure += c.IndepFailure
		t.Known += c.Known
		t.RecurringFailed += c.RecurringFailed
		t.Corrected += c.Corrected
		t.CorrectionRuns += c.CorrectionRuns
		t.CorrectionEvents += c.CorrectionEvents
		t.Eligible += c.Eligible
		t.FlagRuns += c.FlagRuns
		t.CaughtRuns += c.CaughtRuns
		t.WithRevision += c.WithRevision
		t.WithTaskKind += c.WithTaskKind
	}
	return t
}

// runMetrics computes the run-cohort metrics and the run completeness block.
func (s *Service) runMetrics(ctx context.Context, q *conn, w *window, comp *Completeness) (runResults, error) {
	totals, err := s.runCohort(ctx, q, w, "")
	if err != nil {
		return runResults{}, fmt.Errorf("run totals: %w", err)
	}
	t := sumRuns(totals)
	var groups []runCounts
	if w.breakdown != "" {
		if groups, err = s.runCohort(ctx, q, w, w.breakdown); err != nil {
			return runResults{}, err
		}
	}
	indep := t.IndepSuccess + t.IndepFailure
	comp.Runs = RunCompleteness{Completed: t.Completed, KnownOutcome: t.Known, IndependentOutcome: indep, WithRevision: t.WithRevision, WithTaskKind: t.WithTaskKind,
		ExcludedConflict: t.Conflicts, LateArrivalsExcluded: t.Late,
		KnownOutcomeCoverage: ratio(t.Known, t.Completed), IndependentCoverage: ratio(indep, t.Completed), RevisionCoverage: ratio(t.WithRevision, t.Completed)}

	var res runResults
	res.taskSuccess = w.rate(TaskSuccessRate, t.IndepSuccess, indep, w.cfg.MinSample)
	res.taskSuccess.Details = []Detail{
		count("completed_runs", t.Completed), count("known_independent_outcome_runs", indep),
		count("excluded_unknown_outcome", t.Unknown), count("excluded_cancelled", t.Cancelled),
		count("excluded_completion_conflict", t.Conflicts), count("excluded_not_independently_checked", t.Unverified),
		count("late_arrivals_excluded", t.Late), coverage("independent_outcome_coverage", indep, t.Completed),
	}
	res.taskSuccess.Breakdown = w.breakdownOf(groups, func(c runCounts) (int64, int64) { return c.IndepSuccess, c.IndepSuccess + c.IndepFailure })

	res.recurring = w.rate(RecurringKnowledgeFailure, t.RecurringFailed, t.Known, w.cfg.MinSample)
	res.recurring.Details = []Detail{
		count("failed_runs_with_recurring_hypothesis", t.RecurringFailed), count("known_outcome_runs", t.Known),
		coverage("known_outcome_coverage", t.Known, t.Completed), count("late_arrivals_excluded", t.Late),
	}
	res.recurring.Caveats = []string{"Suspected link only: a detector linked these runs to a recurring hypothesis. It does not show that knowledge was the reason they failed."}
	res.recurring.Breakdown = w.breakdownOf(groups, func(c runCounts) (int64, int64) { return c.RecurringFailed, c.Known })

	res.correction = w.rate(HumanCorrectionRate, t.Corrected, t.Eligible, w.cfg.MinSample)
	per100 := Detail{Name: "correction_events_per_100_runs", Unit: "events_per_100_runs", Value: nil, Numerator: new(t.CorrectionEvents), Denominator: new(t.Eligible)}
	if t.Eligible > 0 {
		per100.Value = new(float64(t.CorrectionEvents) * 100 / float64(t.Eligible))
	}
	res.correction.Details = []Detail{
		count("runs_with_classified_correction", t.Corrected), count("runs_with_correction_events", t.CorrectionRuns),
		count("correction_events", t.CorrectionEvents), per100,
		// Catch recall (ADR 0025): of runs with a correction event, the share
		// whose agent also raised a flag. It measures the Andon path.
		count("runs_with_flag", t.FlagRuns), coverage("flag_catch_recall", t.CaughtRuns, t.CorrectionRuns),
		count("excluded_completion_conflict", t.Conflicts), count("late_arrivals_excluded", t.Late),
	}
	if t.CorrectionRuns > t.Corrected {
		res.correction.Caveats = []string{fmt.Sprintf("%d runs have correction events that are not classified: their text was not stored or no classification exists yet. They are not in the numerator.", t.CorrectionRuns-t.Corrected)}
	}
	res.correction.Breakdown = w.breakdownOf(groups, func(c runCounts) (int64, int64) { return c.Corrected, c.Eligible })
	return res, nil
}

// breakdownOf builds a breakdown from grouped counts, or nil when none was
// requested. A group below the configured size is suppressed and counted, so a
// very small cohort cannot identify a run or an actor.
func (w *window) breakdownOf(groups []runCounts, pick func(runCounts) (int64, int64)) *Breakdown {
	if w.breakdown == "" {
		return nil
	}
	b := &Breakdown{By: w.breakdown, MinGroup: w.cfg.SuppressBreakdownBelow, Groups: []Group{}}
	slices.SortFunc(groups, func(a, b runCounts) int { return cmp.Compare(a.Key, b.Key) })
	for _, g := range groups {
		num, den := pick(g)
		if den == 0 {
			continue
		}
		if den < int64(w.cfg.SuppressBreakdownBelow) {
			b.SuppressedGroups++
			continue
		}
		status, _ := statusFor(den, w.cfg.MinSample)
		b.Groups = append(b.Groups, Group{Key: g.Key, Value: ratio(num, den), Numerator: num, Denominator: den, Status: status})
	}
	return b
}
