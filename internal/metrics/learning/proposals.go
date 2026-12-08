package learning

import (
	"context"
	"fmt"
)

// retrievalNoHit measures server-observed published retrieval: search, get
// and context. List reads (browsing) are logged as operation list and are not
// retrievals, so they are excluded. Every logged
// event was an authorised, available read: requests that were refused or that
// found the release unavailable never reach the log, so they are not in the
// denominator.
func (s *Service) retrievalNoHit(ctx context.Context, q *conn, w *window, comp *Completeness) (Metric, error) {
	if !w.filtersApply(RetrievalNoHitRate) {
		return unavailable(RetrievalNoHitRate, ReasonFilterNotApplied), nil
	}
	var total, empty int64
	err := q.row(ctx, `SELECT count(*), count(*) FILTER (WHERE result_count = 0) FROM query_logs
		WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3 AND created_at <= $4
		  AND operation <> 'list'`,
		w.ws, w.from, w.to, w.asOf).Scan(&total, &empty)
	if err != nil {
		return Metric{}, fmt.Errorf("retrieval no-hit: %w", err)
	}
	comp.Retrieval.ObservedEvents = total
	m := w.rate(RetrievalNoHitRate, empty, total, w.cfg.MinSample)
	m.Details = []Detail{count("observed_events", total), count("zero_hit_events", empty), count("events_with_hits", total-empty)}
	if !comp.Retrieval.WindowRetained && !w.from.IsZero() && w.from.Before(w.floor) {
		m.Caveats = append(m.Caveats, "The window starts before the retention floor. Earlier retrieval logs may have been removed, so the denominator can be incomplete.")
	}
	return m, nil
}

// proposalSQL derives terminal proposal decisions from receipts: a merge link
// for a merge, and the first rejected gap event of the latest pull request
// proposal for a rejection or an unmerged close. Pending is the proposals with
// a pull request and neither, as of the cutoff.
const proposalSQL = `
WITH props AS (
    SELECT p.id, p.gap_ids, p.created_at, p.git_pr_number
      FROM proposals p
     WHERE p.workspace_id = $1 AND p.created_at <= $4
       AND ($5::text = '' OR EXISTS (SELECT 1 FROM gap_reports g
             WHERE g.workspace_id = p.workspace_id AND g.id = ANY(p.gap_ids) AND g.task_kind = $5))
), merged AS (
    SELECT l.proposal_id AS id, min(l.recorded_at) AS at
      FROM proposal_merge_links l JOIN props p ON p.id = l.proposal_id
     WHERE l.workspace_id = $1 AND l.recorded_at <= $4
     GROUP BY l.proposal_id
), opened AS (
    SELECT p.* FROM props p WHERE p.git_pr_number > 0 OR EXISTS (SELECT 1 FROM merged m WHERE m.id = p.id)
), rejected AS (
    SELECT o.id, min(e.created_at) AS at
      FROM opened o
      JOIN gap_events e ON e.workspace_id = $1 AND e.gap_id = ANY(o.gap_ids) AND e.to_state = 'rejected' AND e.created_at <= $4
     WHERE NOT EXISTS (SELECT 1 FROM merged m WHERE m.id = o.id)
       AND NOT EXISTS (SELECT 1 FROM opened o2
             WHERE (o2.created_at, o2.id) > (o.created_at, o.id) AND e.gap_id = ANY(o2.gap_ids) AND o2.created_at <= e.created_at)
     GROUP BY o.id
)
SELECT (SELECT count(*) FROM merged WHERE at >= $2 AND at < $3),
       (SELECT count(*) FROM rejected WHERE at >= $2 AND at < $3),
       (SELECT count(*) FROM opened o WHERE NOT EXISTS (SELECT 1 FROM merged m WHERE m.id = o.id)
                                         AND NOT EXISTS (SELECT 1 FROM rejected r WHERE r.id = o.id))`

func (s *Service) proposalAcceptance(ctx context.Context, q *conn, w *window, _ *Completeness) (Metric, error) {
	if !w.filtersApply(ProposalAcceptanceRate) {
		return unavailable(ProposalAcceptanceRate, ReasonFilterNotApplied), nil
	}
	var merged, rejected, pending int64
	if err := q.row(ctx, proposalSQL, w.ws, w.from, w.to, w.asOf, w.task).Scan(&merged, &rejected, &pending); err != nil {
		return Metric{}, fmt.Errorf("proposal acceptance: %w", err)
	}
	m := w.rate(ProposalAcceptanceRate, merged, merged+rejected, w.cfg.MinSample)
	m.Details = []Detail{count("merged_proposals", merged), count("rejected_or_closed_unmerged_proposals", rejected), count("pending_proposals_at_as_of", pending)}
	return m, nil
}

// costSQL prices nothing: it returns the known token usage of the attempts
// linked to the proposals merged in the window.
const costSQL = `
WITH merged AS (
    SELECT l.proposal_id AS id, min(l.recorded_at) AS at
      FROM proposal_merge_links l
     WHERE l.workspace_id = $1 AND l.recorded_at <= $4
     GROUP BY l.proposal_id
), cohort AS (
    SELECT p.id, p.model_name, p.input_tokens, p.output_tokens
      FROM merged m JOIN proposals p ON p.workspace_id = $1 AND p.id = m.id
     WHERE m.at >= $2 AND m.at < $3
       AND ($5::text = '' OR EXISTS (SELECT 1 FROM gap_reports g
             WHERE g.workspace_id = p.workspace_id AND g.id = ANY(p.gap_ids) AND g.task_kind = $5))
), usage AS (
    SELECT c.id,
           EXISTS (SELECT 1 FROM investigation_attempts a JOIN curator_budgets b
                     ON b.workspace_id = a.workspace_id AND b.attempt_id = a.id
                    WHERE a.workspace_id = $1 AND a.proposal_id = c.id) AS has_budget,
           c.model_name <> '' AS legacy,
           coalesce((SELECT sum(x.input_tokens) FROM investigation_attempts a JOIN curator_actions x
                       ON x.workspace_id = a.workspace_id AND x.attempt_id = a.id AND x.kind = 'model'
                      WHERE a.workspace_id = $1 AND a.proposal_id = c.id), 0)::bigint AS in_tok,
           coalesce((SELECT sum(x.output_tokens) FROM investigation_attempts a JOIN curator_actions x
                       ON x.workspace_id = a.workspace_id AND x.attempt_id = a.id AND x.kind = 'model'
                      WHERE a.workspace_id = $1 AND a.proposal_id = c.id), 0)::bigint AS out_tok,
           c.input_tokens::bigint AS legacy_in, c.output_tokens::bigint AS legacy_out
      FROM cohort c
)
SELECT count(*),
       count(*) FILTER (WHERE has_budget OR legacy),
       coalesce(sum(CASE WHEN has_budget THEN in_tok WHEN legacy THEN legacy_in ELSE 0 END), 0)::bigint,
       coalesce(sum(CASE WHEN has_budget THEN out_tok WHEN legacy THEN legacy_out ELSE 0 END), 0)::bigint
  FROM usage`

// curatorCost reports known token usage and, only when an operator stated a
// tariff and every merged proposal has known usage, the priced cost per
// accepted proposal. Unknown usage or no tariff gives a null cost.
func (s *Service) curatorCost(ctx context.Context, q *conn, w *window) (Metric, error) {
	if !w.filtersApply(CuratorCostPerAccepted) {
		return unavailable(CuratorCostPerAccepted, ReasonFilterNotApplied), nil
	}
	var merged, known, in, out int64
	if err := q.row(ctx, costSQL, w.ws, w.from, w.to, w.asOf, w.task).Scan(&merged, &known, &in, &out); err != nil {
		return Metric{}, fmt.Errorf("curator cost: %w", err)
	}
	def := definition(CuratorCostPerAccepted)
	m := Metric{ID: def.ID, Name: def.Name, Evidence: def.Evidence, Unit: def.Unit, SampleSize: merged}
	m.Details = []Detail{
		count("merged_proposals", merged), count("merged_proposals_with_known_usage", known),
		count("merged_proposals_missing_usage", merged-known),
		count("known_input_tokens", in), count("known_output_tokens", out),
		{Name: "known_tokens_per_accepted", Unit: "tokens", Value: ratio(in+out, known), Numerator: i64(in + out), Denominator: i64(known)},
	}
	t := w.cfg.Tariff
	switch {
	case merged == 0:
		m.Status, m.Reason = StatusInsufficientData, ReasonZeroDenominator
	case t == nil:
		m.Status, m.Reason = StatusUnavailable, ReasonNoTariff
	case known < merged:
		m.Status, m.Reason = StatusInsufficientData, ReasonUsageIncomplete
	default:
		total := (in*t.InputMicrosPer1K + out*t.OutputMicrosPer1K) / 1000
		m.Numerator, m.Denominator, m.Value = i64(total), i64(merged), ratio(total, merged)
		m.Status, m.Reason = w.statusFor(merged, w.cfg.MinSample)
		m.Details = append(m.Details, Detail{Name: "priced_total_micros", Unit: unitMicros, Value: f64(float64(total)),
			Note: fmt.Sprintf("tariff %s in %s", t.Version, t.Currency)})
	}
	if t != nil {
		m.Caveats = append(m.Caveats, fmt.Sprintf("Priced with tariff %s in %s. The price is operator-stated and is not a bill.", t.Version, t.Currency))
	}
	return m, nil
}
