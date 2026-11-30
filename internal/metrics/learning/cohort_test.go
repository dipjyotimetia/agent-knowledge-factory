package learning_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
)

func counts(t *testing.T, m learning.Metric, want map[string]int64) {
	t.Helper()
	for name, n := range want {
		d := detail(t, m, name)
		if d.Value == nil || int64(*d.Value) != n {
			t.Errorf("%s %s = %s, want %d", m.ID, name, learning.Num(d.Value), n)
		}
	}
}

func near(a *float64, b float64) bool { return a != nil && math.Abs(*a-b) < 1e-9 }

// 36-A: duplicates and retries are collapsed before they are counted. A run
// whose events were delivered twice gives the same report as one delivered once.
func Test36ADuplicateDeliveriesAndRetriesAreNotDoubleCounted(t *testing.T) {
	twice := newRig(t, 60)
	once := newRigWith(t, 60, func(f *metricstest.Fixture) {
		for n := range f.Runs {
			f.Runs[n].Deliveries = 1
		}
	})
	var events int
	err := twice.app.WithWorkspace(context.Background(), twice.ws, func(ctx context.Context, tx pgxTx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM experience_events WHERE run_id = 'r12'`).Scan(&events)
	})
	if err != nil || events != 2 {
		t.Fatalf("r12 holds %d events (%v): the second delivery must not be stored", events, err)
	}
	if a, b := normalised(t, twice.compute()), normalised(t, once.compute()); a != b {
		t.Fatalf("a duplicate delivery changed the report:\n%s\n---\n%s", a, b)
	}
	// Counting a run once also means counting a gap and a proposal once: the
	// duplicate gap g10 and the rows of a retried proposal add nothing.
	rep := twice.compute()
	if lat := find(t, rep, learning.GapResolutionLatency, nil); detail(t, lat, "cohort_gaps").Value == nil || *detail(t, lat, "cohort_gaps").Value != 12 {
		t.Errorf("cohort gaps %s: the duplicate gap g10 must not enter the cohort", learning.Num(detail(t, lat, "cohort_gaps").Value))
	}
}

// 36-A: unknown, cancelled, conflicting, unchecked, pending and invalid cases are
// excluded from the rates and shown beside them.
func Test36AExclusionsPendingAndInvalidAreShownNotCounted(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute()
	counts(t, find(t, rep, learning.TaskSuccessRate, nil), map[string]int64{
		"completed_runs": 15, "known_independent_outcome_runs": 10, "excluded_unknown_outcome": 1, "excluded_cancelled": 1,
		"excluded_completion_conflict": 1, "excluded_not_independently_checked": 2, "late_arrivals_excluded": 1,
	})
	if cov := detail(t, find(t, rep, learning.TaskSuccessRate, nil), "independent_outcome_coverage"); !near(cov.Value, 10.0/15) {
		t.Errorf("coverage %s", learning.Num(cov.Value))
	}
	counts(t, find(t, rep, learning.ProposalAcceptanceRate, nil), map[string]int64{
		"merged_proposals": 6, "rejected_or_closed_unmerged_proposals": 1, "pending_proposals_at_as_of": 1,
	})
	fixture := map[string]string{"runner_kind": "fixture"}
	delta := find(t, rep, learning.ReplayPairedDelta, fixture)
	counts(t, delta, map[string]int64{"pairs": 12, "eligible_pairs": 11, "invalid_pairs": 1, "improved_pairs": 3, "regressed_pairs": 2, "tied_pass_pairs": 4, "tied_fail_pairs": 2})
	if *delta.Denominator != 11 {
		t.Errorf("an invalid trial must leave the denominator: %d", *delta.Denominator)
	}
	c := rep.Completeness
	if c.Runs.Completed != 15 || c.Runs.KnownOutcome != 12 || c.Runs.IndependentOutcome != 10 || c.Runs.ExcludedConflict != 1 || c.Runs.LateArrivalsExcluded != 1 {
		t.Errorf("run completeness %+v", c.Runs)
	}
	if c.Replay.Comparisons != 3 || c.Replay.PairsObserved != 18 || c.Replay.PairsMissing == nil || *c.Replay.PairsMissing != 0 {
		t.Errorf("replay completeness %+v", c.Replay)
	}
	if c.Runs.IndependentCoverage == nil || !near(c.Runs.IndependentCoverage, 10.0/15) {
		t.Errorf("independent coverage %s", learning.Num(c.Runs.IndependentCoverage))
	}
}

// 36-A: the latency percentiles, the open backlog and its ages are exact.
func Test36ALatencyBacklogAndRecurrenceAreExact(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute()
	lat := find(t, rep, learning.GapResolutionLatency, nil)
	want := map[string]float64{"published_p50": 43200, "published_p95": 86400, "verified_p50": 129600, "verified_p95": 172800,
		"open_age_p50": 2592000, "open_age_p95": 3801600, "open_age_max": 3801600}
	for name, v := range want {
		if d := detail(t, lat, name); !near(d.Value, v) {
			t.Errorf("%s = %s, want %v", name, learning.Num(d.Value), v)
		}
	}
	counts(t, lat, map[string]int64{"cohort_gaps": 12, "gaps_published": 7, "gaps_verified": 6, "closed_without_publication": 1, "open_backlog": 4})
	rec := find(t, rep, learning.KnowledgeRecurrenceRate, nil)
	counts(t, rec, map[string]int64{"verified_gaps_in_window": 5, "verified_gaps_follow_up_elapsed": 4, "recurred_within_follow_up": 1,
		"censored_follow_up_not_elapsed": 1, "censored_with_recurrence_so_far": 1, "legacy_unverified_excluded": 1, "follow_up_days": 30})
}

// 36-D: cohorts that differ in dataset, configuration, model or mode are never
// pooled, a paired delta uses matching pairs only, and a live model result is a
// separate evidence class from the deterministic runner.
func Test36DMixedCohortsAreNotPooledAndPairsMatch(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute()
	var cohorts = map[string]learning.Metric{}
	for _, m := range rep.Metrics {
		if m.ID == learning.ReplayPairedDelta {
			cohorts[m.Cohort["mode"]] = m
		}
	}
	if len(cohorts) != 2 {
		t.Fatalf("expected a deterministic and a live cohort, got %d", len(cohorts))
	}
	if det, live := cohorts["deterministic"], cohorts["live"]; det.Evidence != learning.EvidenceReplayDeterm || live.Evidence != learning.EvidenceReplayLive {
		t.Errorf("evidence classes %s %s", det.Evidence, live.Evidence)
	} else if *det.Denominator != 11 || *live.Denominator != 6 || det.Cohort["agent_config_digest"] == live.Cohort["agent_config_digest"] {
		t.Errorf("cohorts were pooled or share a configuration: %d %d", *det.Denominator, *live.Denominator)
	}
	for _, m := range rep.Metrics {
		if (m.ID == learning.ReplayTaskSuccess || m.ID == learning.ReplayPairedDelta) && m.Cohort["model_id"] == "" {
			t.Errorf("a replay row without a cohort: %+v", m)
		}
	}
	// An orphan trial (a baseline trial with no candidate partner) and a trial
	// of an unfinished comparison add nothing to a delta.
	r.exec(`INSERT INTO execution_trials(workspace_id,comparison_id,case_id,arm,trial,outcome,safety_failure,expected_refs_cited,tool_count,latency_ms,input_tokens,output_tokens,usage_source,artifact_digest,subject_id)
		VALUES($1,$2,'case-access','baseline',3,'pass',false,false,0,0,0,0,'none',$3,'fixture')`, r.ws, r.ids.Comparisons["cmp1"], digestOf("orphan"))
	again := r.compute()
	if a, b := normalised(t, rep), normalised(t, again); a != b {
		t.Errorf("an unpaired trial changed the report")
	}
}

// 36-D: cost is null when it is unknown, with the reason, and priced only when
// a tariff is stated and every merged proposal has known usage.
func Test36DMissingCostIsNullNeverZero(t *testing.T) {
	r := newRig(t, 60)
	cost := find(t, r.compute(), learning.CuratorCostPerAccepted, nil)
	if cost.Value != nil || cost.Status != learning.StatusInsufficientData || cost.Reason != learning.ReasonUsageIncomplete {
		t.Errorf("one proposal has no usage, so cost is unknown: %+v", cost)
	}
	counts(t, cost, map[string]int64{"merged_proposals": 6, "merged_proposals_with_known_usage": 5, "merged_proposals_missing_usage": 1, "known_input_tokens": 6500, "known_output_tokens": 3250})

	priced := find(t, r.compute(func(p *learning.Params) { p.TaskKind = "payment-reconciliation" }), learning.CuratorCostPerAccepted, nil)
	if !near(priced.Value, 17062.5) || *priced.Numerator != 68250 || *priced.Denominator != 4 {
		t.Errorf("priced cost %s %s/%s", learning.Num(priced.Value), learning.Int(priced.Numerator), learning.Int(priced.Denominator))
	}
	if priced.Unit != "micros" || len(priced.Caveats) == 0 {
		t.Errorf("the price must carry its tariff: %+v", priced)
	}

	noTariff := r.service()
	noTariff.Config.Tariff = nil
	rep, err := noTariff.Compute(context.Background(), r.params(func(p *learning.Params) { p.TaskKind = "payment-reconciliation" }))
	if err != nil {
		t.Fatal(err)
	}
	if m := find(t, rep, learning.CuratorCostPerAccepted, nil); m.Value != nil || m.Status != learning.StatusUnavailable || m.Reason != learning.ReasonNoTariff {
		t.Errorf("without a tariff cost is unavailable: %+v", m)
	}
	if rep.Versions.TariffVersion != nil {
		t.Errorf("no tariff, so no tariff version: %v", *rep.Versions.TariffVersion)
	}
}

// 36-D: the report never states a cause. Every sentence the report carries is
// free of causal wording, and states that a metric is not proof of causality.
func Test36DNoCausalClaimsInTheReportText(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) { p.Breakdown = "task_kind" })
	var text []string
	text = append(text, rep.Notes...)
	for _, d := range rep.Definitions {
		text = append(text, d.Name, d.Formula, d.Cohort)
		text = append(text, d.Caveats...)
	}
	for _, m := range rep.Metrics {
		text = append(text, m.Name)
		text = append(text, m.Caveats...)
		for _, d := range m.Details {
			text = append(text, d.Name, d.Note)
		}
	}
	text = append(text, learning.Markdown(rep))
	for _, s := range text {
		if causal.MatchString(s) {
			t.Errorf("causal wording: %q", causal.FindString(s))
		}
	}
	if !contains(rep.Notes, "not proof of causality") {
		t.Errorf("the report must say a metric is not proof of causality: %v", rep.Notes)
	}
	if m := find(t, rep, learning.RecurringKnowledgeFailure, nil); !containsAny(m.Caveats, "Suspected link only") {
		t.Errorf("the recurring failure rate must be labelled suspected: %v", m.Caveats)
	}
}

func contains(list []string, sub string) bool { return containsAny(list, sub) }

var _ = time.Second
