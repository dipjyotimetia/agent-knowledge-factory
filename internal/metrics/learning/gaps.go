package learning

import (
	"context"
)

// gapLatencySQL measures canonical gaps created in the window. Percentiles use
// percentile_disc, which is nearest rank. The open backlog is the cohort's gaps
// that neither reached publication nor closed, aged to the cutoff.
const gapLatencySQL = `
WITH g AS (
    SELECT g.id, g.created_at,
           (SELECT min(e.created_at) FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state = 'published' AND e.created_at <= $4) AS published_at,
           (SELECT min(e.created_at) FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state = 'verified' AND e.created_at <= $4) AS verified_at,
           EXISTS (SELECT 1 FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state IN ('rejected','duplicate','insufficient-evidence','cancelled','failed') AND e.created_at <= $4) AS closed
      FROM gap_reports g
     WHERE g.workspace_id = $1 AND g.canonical_gap_id IS NULL
       AND g.created_at >= $2 AND g.created_at < $3 AND g.created_at <= $4
       AND ($5::text = '' OR g.task_kind = $5)
)
SELECT count(*),
       count(*) FILTER (WHERE published_at IS NOT NULL),
       count(*) FILTER (WHERE verified_at IS NOT NULL),
       count(*) FILTER (WHERE published_at IS NULL AND closed),
       count(*) FILTER (WHERE published_at IS NULL AND NOT closed),
       percentile_disc(0.5) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM published_at - created_at))::float8) FILTER (WHERE published_at IS NOT NULL),
       percentile_disc(0.95) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM published_at - created_at))::float8) FILTER (WHERE published_at IS NOT NULL),
       percentile_disc(0.5) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM verified_at - created_at))::float8) FILTER (WHERE verified_at IS NOT NULL),
       percentile_disc(0.95) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM verified_at - created_at))::float8) FILTER (WHERE verified_at IS NOT NULL),
       percentile_disc(0.5) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM $4::timestamptz - created_at))::float8) FILTER (WHERE published_at IS NULL AND NOT closed),
       percentile_disc(0.95) WITHIN GROUP (ORDER BY greatest(0, extract(epoch FROM $4::timestamptz - created_at))::float8) FILTER (WHERE published_at IS NULL AND NOT closed),
       max(greatest(0, extract(epoch FROM $4::timestamptz - created_at))::float8) FILTER (WHERE published_at IS NULL AND NOT closed)
  FROM g`

func (s *Service) gapLatency(ctx context.Context, q *conn, w *window, _ *Completeness) (Metric, error) {
	if !w.filtersApply(GapResolutionLatency) {
		return unavailable(GapResolutionLatency, ReasonFilterNotApplied), nil
	}
	var total, published, verified, closed, open int64
	var p50, p95, v50, v95, o50, o95, oMax *float64
	if err := q.row(ctx, gapLatencySQL, w.ws, w.from, w.to, w.asOf, w.task).
		Scan(&total, &published, &verified, &closed, &open, &p50, &p95, &v50, &v95, &o50, &o95, &oMax); err != nil {
		return Metric{}, err
	}
	def := definition(GapResolutionLatency)
	m := Metric{ID: def.ID, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, Value: p50, SampleSize: published,
		Numerator: nil, Denominator: nil}
	m.Status, m.Reason = w.statusFor(published, w.cfg.MinSample)
	m.Details = []Detail{
		count("cohort_gaps", total), count("gaps_published", published), count("gaps_verified", verified),
		{Name: "published_p50", Unit: unitSeconds, Value: p50}, {Name: "published_p95", Unit: unitSeconds, Value: p95},
		{Name: "verified_p50", Unit: unitSeconds, Value: v50}, {Name: "verified_p95", Unit: unitSeconds, Value: v95},
		count("closed_without_publication", closed), count("open_backlog", open),
		{Name: "open_age_p50", Unit: unitSeconds, Value: o50}, {Name: "open_age_p95", Unit: unitSeconds, Value: o95},
		{Name: "open_age_max", Unit: unitSeconds, Value: oMax},
	}
	if open+closed > 0 {
		m.Caveats = append(m.Caveats, "Percentiles describe only the gaps that reached publication. The open backlog and the gaps closed without publication are not in them.")
	}
	return m, nil
}

// verifiedSQL classifies the published cohort by the proof it holds now and by
// the verification it once had. A rollback or quarantine moves a gap from valid
// to invalidated and leaves its verified history in place.
const verifiedSQL = `
WITH g AS (
    SELECT g.id, g.state, coalesce(g.proof_kind, '') AS proof_kind,
           (SELECT min(e.created_at) FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state = 'published' AND e.created_at <= $4) AS published_at,
           EXISTS (SELECT 1 FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state = 'verified' AND e.created_at <= $4) AS was_verified,
           EXISTS (SELECT 1 FROM gap_release_effects x JOIN workspaces w ON w.id = x.workspace_id
                    WHERE x.workspace_id = g.workspace_id AND x.gap_id = g.id AND x.effect = 'effective' AND NOT w.retrieval_unavailable) AS effective,
           EXISTS (SELECT 1 FROM gap_release_effects x WHERE x.workspace_id = g.workspace_id AND x.gap_id = g.id AND x.effect = 'invalidated') AS invalidated,
           EXISTS (SELECT 1 FROM gap_release_effects x WHERE x.workspace_id = g.workspace_id AND x.gap_id = g.id AND x.effect = 'inactive') AS inactive
      FROM gap_reports g
     WHERE g.workspace_id = $1 AND g.canonical_gap_id IS NULL AND g.created_at <= $4
       AND ($5::text = '' OR g.task_kind = $5)
), c AS (
    SELECT *, (state = 'verified' AND proof_kind IN ('retrieval','execution') AND effective) AS valid
      FROM g WHERE published_at >= $2 AND published_at < $3
)
SELECT count(*),
       count(*) FILTER (WHERE valid),
       count(*) FILTER (WHERE valid AND proof_kind = 'retrieval'),
       count(*) FILTER (WHERE valid AND proof_kind = 'execution'),
       count(*) FILTER (WHERE was_verified AND proof_kind IN ('retrieval','execution')),
       count(*) FILTER (WHERE was_verified AND proof_kind = 'legacy-unverified'),
       count(*) FILTER (WHERE NOT valid AND invalidated),
       count(*) FILTER (WHERE NOT valid AND NOT invalidated AND inactive),
       count(*) FILTER (WHERE NOT was_verified)
  FROM c`

func (s *Service) verifiedGaps(ctx context.Context, q *conn, w *window, _ *Completeness) (Metric, error) {
	if !w.filtersApply(VerifiedGapRate) {
		return unavailable(VerifiedGapRate, ReasonFilterNotApplied), nil
	}
	var published, valid, validRetrieval, validExecution, everVerified, legacy, invalidated, inactive, unverified int64
	if err := q.row(ctx, verifiedSQL, w.ws, w.from, w.to, w.asOf, w.task).
		Scan(&published, &valid, &validRetrieval, &validExecution, &everVerified, &legacy, &invalidated, &inactive, &unverified); err != nil {
		return Metric{}, err
	}
	m := w.rate(VerifiedGapRate, valid, published, w.cfg.MinSample)
	m.Details = []Detail{
		count("published_gaps", published), count("valid_proof_gaps", valid),
		count("valid_retrieval_proof_gaps", validRetrieval), count("valid_execution_proof_gaps", validExecution),
		count("historically_verified_gaps", everVerified), count("invalidated_proof_gaps", invalidated),
		count("inactive_proof_gaps", inactive), count("legacy_unverified_gaps", legacy), count("published_without_verification", unverified),
		coverage("historical_verification_rate", everVerified, published),
	}
	return m, nil
}

// recurrenceSQL counts verified gaps by whether their follow-up window has
// elapsed and whether a linked recurrence gap appeared inside it. A gap whose
// window has not elapsed is censored: it is counted and never read as a gap
// that did not recur.
const recurrenceSQL = `
WITH v AS (
    SELECT g.id, coalesce(g.proof_kind, '') AS proof_kind,
           (SELECT min(e.created_at) FROM gap_events e WHERE e.workspace_id = g.workspace_id AND e.gap_id = g.id
               AND e.to_state = 'verified' AND e.created_at <= $4) AS verified_at
      FROM gap_reports g
     WHERE g.workspace_id = $1 AND g.canonical_gap_id IS NULL AND g.created_at <= $4
       AND ($5::text = '' OR g.task_kind = $5)
), c AS (
    SELECT * FROM v WHERE verified_at >= $2 AND verified_at < $3
), f AS (
    SELECT c.*, make_interval(days => $6::int) AS follow,
           EXISTS (SELECT 1 FROM gap_reports r WHERE r.workspace_id = $1 AND r.recurrence_of = c.id
               AND r.created_at > c.verified_at AND r.created_at <= c.verified_at + make_interval(days => $6::int) AND r.created_at <= $4) AS recurred
      FROM c
)
SELECT count(*) FILTER (WHERE proof_kind IN ('retrieval','execution')),
       count(*) FILTER (WHERE proof_kind IN ('retrieval','execution') AND verified_at + follow <= $4),
       count(*) FILTER (WHERE proof_kind IN ('retrieval','execution') AND verified_at + follow <= $4 AND recurred),
       count(*) FILTER (WHERE proof_kind IN ('retrieval','execution') AND verified_at + follow > $4),
       count(*) FILTER (WHERE proof_kind IN ('retrieval','execution') AND verified_at + follow > $4 AND recurred),
       count(*) FILTER (WHERE proof_kind = 'legacy-unverified')
  FROM f`

func (s *Service) knowledgeRecurrence(ctx context.Context, q *conn, w *window, _ *Completeness) (Metric, error) {
	if !w.filtersApply(KnowledgeRecurrenceRate) {
		return unavailable(KnowledgeRecurrenceRate, ReasonFilterNotApplied), nil
	}
	var verified, elapsed, recurred, censored, censoredRecurred, legacy int64
	if err := q.row(ctx, recurrenceSQL, w.ws, w.from, w.to, w.asOf, w.task, w.followDays).
		Scan(&verified, &elapsed, &recurred, &censored, &censoredRecurred, &legacy); err != nil {
		return Metric{}, err
	}
	m := w.rate(KnowledgeRecurrenceRate, recurred, elapsed, w.cfg.MinSample)
	m.Details = []Detail{
		count("follow_up_days", int64(w.followDays)), count("verified_gaps_in_window", verified),
		count("verified_gaps_follow_up_elapsed", elapsed), count("recurred_within_follow_up", recurred),
		count("censored_follow_up_not_elapsed", censored), count("censored_with_recurrence_so_far", censoredRecurred),
		count("legacy_unverified_excluded", legacy),
	}
	if censored > 0 {
		m.Caveats = append(m.Caveats, "Gaps whose follow-up window has not elapsed are censored. They are not counted as non-recurrence and are not in the denominator.")
	}
	return m, nil
}
