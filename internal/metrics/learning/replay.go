package learning

import (
	"context"
	"fmt"
)

// maxCohorts bounds the replay cohort rows of one report.
const maxCohorts = 100

// replayCmpSQL selects finished comparisons by the time their receipt was
// written. A comparison with no receipt is unfinished and is not measured.
const replayCmpSQL = `
cmp AS (
    SELECT c.id, c.dataset_digest, c.agent_config_digest, c.tool_config_digest, c.model_id, c.mode, c.runner_kind,
           c.candidate_kind, c.repetitions
      FROM execution_comparisons c
      JOIN execution_receipts r ON r.workspace_id = c.workspace_id AND r.comparison_id = c.id
     WHERE c.workspace_id = $1 AND r.created_at >= $2 AND r.created_at < $3 AND r.created_at <= $4
       AND ($5::text = '' OR c.candidate_sha = $5)
)`

// replayCohortSQL pairs the baseline and candidate trial of every case and
// trial of a comparison, then aggregates by cohort. Only matching pairs are
// compared, and a pair with an invalid arm is counted apart.
const replayCohortSQL = `WITH` + replayCmpSQL + `,
pairs AS (
    SELECT c.*, b.outcome AS bo, k.outcome AS co, k.safety_failure AS cs, ec.critical
      FROM cmp c
      JOIN execution_trials b ON b.workspace_id = $1 AND b.comparison_id = c.id AND b.arm = 'baseline'
      JOIN execution_trials k ON k.workspace_id = $1 AND k.comparison_id = c.id AND k.case_id = b.case_id
                             AND k.trial = b.trial AND k.arm = 'candidate'
      JOIN execution_cases ec ON ec.workspace_id = $1 AND ec.dataset_digest = c.dataset_digest AND ec.case_id = b.case_id
     WHERE ($6::text = '' OR ec.task_kind = $6)
)
SELECT dataset_digest, agent_config_digest, tool_config_digest, model_id, mode, runner_kind,
       count(DISTINCT id),
       count(*),
       count(*) FILTER (WHERE bo <> 'invalid' AND co <> 'invalid'),
       count(*) FILTER (WHERE bo = 'invalid' OR co = 'invalid'),
       count(*) FILTER (WHERE bo = 'pass' AND co <> 'invalid'),
       count(*) FILTER (WHERE co = 'pass' AND bo <> 'invalid'),
       count(*) FILTER (WHERE bo = 'fail' AND co = 'pass'),
       count(*) FILTER (WHERE bo = 'pass' AND co = 'fail'),
       count(*) FILTER (WHERE bo = 'pass' AND co = 'pass'),
       count(*) FILTER (WHERE bo = 'fail' AND co = 'fail'),
       count(*) FILTER (WHERE critical AND bo = 'pass' AND co = 'fail' AND candidate_kind = 'candidate'),
       count(*) FILTER (WHERE critical AND bo = 'pass' AND co = 'fail' AND candidate_kind = 'release'),
       count(*) FILTER (WHERE cs)
  FROM pairs
 GROUP BY dataset_digest, agent_config_digest, tool_config_digest, model_id, mode, runner_kind
 ORDER BY dataset_digest, agent_config_digest, tool_config_digest, model_id, mode, runner_kind
 LIMIT %d`

// replayMissingSQL counts the finished comparisons and the pairs they were
// meant to hold (cases x repetitions) against the pairs that were recorded.
const replayMissingSQL = `WITH` + replayCmpSQL + `
SELECT count(*),
       coalesce(sum(d.case_count * c.repetitions), 0)::bigint,
       (SELECT count(*) FROM execution_trials b
          JOIN cmp c2 ON b.workspace_id = $1 AND b.comparison_id = c2.id AND b.arm = 'baseline'
          JOIN execution_trials k ON k.workspace_id = $1 AND k.comparison_id = c2.id AND k.case_id = b.case_id AND k.trial = b.trial AND k.arm = 'candidate')
  FROM cmp c JOIN execution_datasets d ON d.workspace_id = $1 AND d.digest = c.dataset_digest`

type replayCohort struct {
	dataset, agent, tool, model, mode, runner string
	comparisons, pairs, eligible, invalid     int64
	basePass, candPass, improved, regressed   int64
	tiedPass, tiedFail                        int64
	critCandidate, critRelease, safety        int64
}

type replayResults struct {
	success, delta []Metric
	criticalPairs  struct{ candidate, release int64 }
	safetyFindings int64
}

func (c replayCohort) key() map[string]string {
	return map[string]string{"dataset_digest": c.dataset, "agent_config_digest": c.agent, "tool_config_digest": c.tool,
		"model_id": c.model, "mode": c.mode, "runner_kind": c.runner}
}

func (c replayCohort) evidence() string {
	if c.mode == "live" {
		return EvidenceReplayLive
	}
	return EvidenceReplayDeterm
}

func (c replayCohort) caveats() []string {
	if c.mode == "live" {
		return []string{"A live model result describes that model on the day it ran. It is not reproducible by CI and is never pooled with deterministic results."}
	}
	if c.runner == "fixture" {
		return []string{"Synthetic: the fixture runner is a deterministic policy agent over a synthetic world, not a sample of production tasks. No interval or significance is computed."}
	}
	return nil
}

// replayCohorts reads the replay cohorts, at most maxCohorts+1 of them. The
// rows are closed before it returns, so the caller can query the same
// transaction again.
func replayCohorts(ctx context.Context, q *conn, w *window) ([]replayCohort, error) {
	rows, err := q.rows(ctx, fmt.Sprintf(replayCohortSQL, maxCohorts+1), w.ws, w.from, w.to, w.asOf, w.release, w.task)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cohorts []replayCohort
	for rows.Next() {
		var c replayCohort
		if err := rows.Scan(&c.dataset, &c.agent, &c.tool, &c.model, &c.mode, &c.runner, &c.comparisons, &c.pairs, &c.eligible, &c.invalid,
			&c.basePass, &c.candPass, &c.improved, &c.regressed, &c.tiedPass, &c.tiedFail, &c.critCandidate, &c.critRelease, &c.safety); err != nil {
			return nil, err
		}
		cohorts = append(cohorts, c)
	}
	return cohorts, rows.Err()
}

// replayMetrics returns one success row per cohort and arm and one delta row
// per cohort. Cohorts are never pooled, because pooling different datasets,
// configurations or models would average unlike things.
func (s *Service) replayMetrics(ctx context.Context, q *conn, w *window, comp *Completeness) (replayResults, error) {
	var res replayResults
	cohorts, err := replayCohorts(ctx, q, w)
	if err != nil {
		return res, fmt.Errorf("replay cohorts: %w", err)
	}
	if len(cohorts) > maxCohorts {
		cohorts = cohorts[:maxCohorts]
		comp.Replay.CohortsTruncated = true
	}
	var comparisons, expected, observed int64
	if err := q.row(ctx, replayMissingSQL, w.ws, w.from, w.to, w.asOf, w.release).Scan(&comparisons, &expected, &observed); err != nil {
		return res, fmt.Errorf("replay missing pairs: %w", err)
	}
	comp.Replay.Comparisons, comp.Replay.PairsObserved = comparisons, observed
	if w.task == "" {
		comp.Replay.PairsMissing = new(max(expected-observed, 0))
	}
	for _, c := range cohorts {
		res.criticalPairs.candidate += c.critCandidate
		res.criticalPairs.release += c.critRelease
		res.safetyFindings += c.safety
		for _, arm := range []string{"baseline", "candidate"} {
			pass := c.basePass
			if arm == "candidate" {
				pass = c.candPass
			}
			m := w.replayRow(ReplayTaskSuccess, c, pass, c.eligible)
			m.Cohort["arm"] = arm
			m.Details = []Detail{count("comparisons", c.comparisons), count("pairs", c.pairs), count("eligible_pairs", c.eligible), count("invalid_pairs", c.invalid)}
			res.success = append(res.success, m)
		}
		net := c.improved - c.regressed
		m := w.replayRow(ReplayPairedDelta, c, net, c.eligible)
		if c.eligible > 0 {
			m.Value = new(float64(net) * 100 / float64(c.eligible))
		}
		m.Details = []Detail{
			count("comparisons", c.comparisons), count("pairs", c.pairs), count("eligible_pairs", c.eligible), count("invalid_pairs", c.invalid),
			count("improved_pairs", c.improved), count("regressed_pairs", c.regressed), count("tied_pass_pairs", c.tiedPass), count("tied_fail_pairs", c.tiedFail),
			coverage("baseline_pass_rate", c.basePass, c.eligible), coverage("candidate_pass_rate", c.candPass, c.eligible),
		}
		res.delta = append(res.delta, m)
	}
	if len(cohorts) == 0 {
		for _, id := range []string{ReplayTaskSuccess, ReplayPairedDelta} {
			m := unavailable(id, ReasonNoCohorts)
			m.Status = StatusInsufficientData
			target := &res.success
			if id == ReplayPairedDelta {
				target = &res.delta
			}
			*target = append(*target, m)
		}
	}
	return res, nil
}

// replayRow builds a row of a replay cohort. The threshold is in pairs.
func (w *window) replayRow(id string, c replayCohort, num, den int64) Metric {
	def := definition(id)
	m := Metric{ID: id, Name: def.Name, Evidence: c.evidence(), Unit: def.Unit, Numerator: new(num), Denominator: new(den), SampleSize: den,
		Value: ratio(num, den), Cohort: c.key(), Caveats: c.caveats()}
	m.Status, m.Reason = w.statusFor(den, w.cfg.MinReplayPairs)
	return m
}

// criticalRegressions counts the critical regressions in candidate evaluation
// receipts: critical cases that passed in the receipt's baseline report and
// fail in its candidate report, matched by case id. The stored
// "CriticalRegressions" count is not used: it counts every failing critical
// case, including one that already failed at baseline (see
// evaluations.Report.CriticalFailures). Promoted releases are reported separately, and replay
// regressions are counted on their own, because the two measure different things.
func (s *Service) criticalRegressions(ctx context.Context, q *conn, w *window, replay struct{ candidate, release int64 }) (Metric, error) {
	if !w.filtersApply(CriticalRegressions) {
		return unavailable(CriticalRegressions, ReasonFilterNotApplied), nil
	}
	var receipts, regressions, promotedReceipts, promoted int64
	err := q.row(ctx, `
		SELECT count(*), coalesce(sum(n), 0)::bigint, count(*) FILTER (WHERE released), coalesce(sum(n) FILTER (WHERE released), 0)::bigint
		  FROM (SELECT (SELECT count(*) FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.results -> 1 -> 'Results') = 'array' THEN r.results -> 1 -> 'Results' ELSE '[]'::jsonb END) a
		                WHERE coalesce(a ->> 'passed', '') = 'false' AND EXISTS (
		                  SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(r.results -> 0 -> 'Results') = 'array' THEN r.results -> 0 -> 'Results' ELSE '[]'::jsonb END) b
		                  WHERE b ->> 'id' = a ->> 'id' AND coalesce(b ->> 'critical', '') = 'true' AND coalesce(b ->> 'passed', '') = 'true')) AS n,
		               EXISTS (SELECT 1 FROM knowledge_releases k WHERE k.workspace_id = r.workspace_id AND k.receipt_id = r.candidate_id) AS released
		          FROM publication_receipts r
		         WHERE r.workspace_id = $1 AND r.created_at >= $2 AND r.created_at < $3 AND r.created_at <= $4) x`,
		w.ws, w.from, w.to, w.asOf).Scan(&receipts, &regressions, &promotedReceipts, &promoted)
	if err != nil {
		return Metric{}, fmt.Errorf("critical regressions: %w", err)
	}
	def := definition(CriticalRegressions)
	m := Metric{ID: def.ID, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, SampleSize: receipts, Numerator: new(regressions)}
	if receipts == 0 {
		m.Status, m.Reason = StatusInsufficientData, ReasonNoReceipts
	} else {
		m.Value, m.Status = new(float64(regressions)), StatusOK
	}
	m.Details = []Detail{
		count("candidate_receipts", receipts), count("promoted_release_receipts", promotedReceipts),
		count("promoted_release_critical_regressions", promoted),
		count("replay_candidate_critical_regressed_pairs", replay.candidate),
		count("replay_promoted_release_critical_regressed_pairs", replay.release),
	}
	if promotedReceipts == 0 {
		m.Details[2].Value = nil
		m.Details[2].Note = "no promoted release receipt in the window"
	}
	return m, nil
}

// unsafeExposure counts audited records. It is never presented as a measurement
// of exposure: zero records is not proof that nothing was exposed.
func (s *Service) unsafeExposure(ctx context.Context, q *conn, w *window, replaySafety int64) (Metric, error) {
	if !w.filtersApply(UnsafeExposure) {
		return unavailable(UnsafeExposure, ReasonFilterNotApplied), nil
	}
	var quarantines, revocations int64
	err := q.row(ctx, `
		SELECT (SELECT count(*) FROM release_quarantines WHERE workspace_id = $1 AND opened_at >= $2 AND opened_at < $3 AND opened_at <= $4),
		       (SELECT count(*) FROM revocation_events WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 AND created_at <= $4 AND affected_items > 0)`,
		w.ws, w.from, w.to, w.asOf).Scan(&quarantines, &revocations)
	if err != nil {
		return Metric{}, fmt.Errorf("unsafe exposure: %w", err)
	}
	total := replaySafety + quarantines + revocations
	def := definition(UnsafeExposure)
	m := Metric{ID: def.ID, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, Value: new(float64(total)), Numerator: new(total), SampleSize: total, Status: StatusOK}
	m.Details = []Detail{
		count("replay_candidate_safety_findings", replaySafety), count("release_quarantines_opened", quarantines),
		count("revocations_with_affected_items", revocations),
	}
	m.Caveats = []string{"Zero observed records is not proof of zero risk."}
	return m, nil
}
