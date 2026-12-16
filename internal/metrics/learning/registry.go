package learning

import "slices"

// Metric IDs. They are stable: the banking showcase and external reports key on them.
const (
	TaskSuccessRate           = "task_success_rate"
	ReplayTaskSuccess         = "replay_task_success"
	ReplayPairedDelta         = "replay_paired_delta"
	RecurringKnowledgeFailure = "recurring_knowledge_failure_rate"
	HumanCorrectionRate       = "human_correction_rate"
	RetrievalNoHitRate        = "retrieval_no_hit_rate"
	ProposalAcceptanceRate    = "proposal_acceptance_rate"
	GapResolutionLatency      = "gap_resolution_latency"
	VerifiedGapRate           = "verified_gap_rate"
	KnowledgeRecurrenceRate   = "knowledge_recurrence_rate"
	CriticalRegressions       = "critical_regressions"
	UnsafeExposure            = "unsafe_exposure"
	CuratorCostPerAccepted    = "curator_cost_per_accepted"
)

const (
	filterTaskKind = "task_kind"
	filterRelease  = "release"
)

// Units.
const (
	unitRatio   = "ratio"
	unitPoints  = "percentage_points"
	unitSeconds = "seconds"
	unitCount   = "count"
	unitMicros  = "micros"
)

// registry is the typed list of metric definitions, in report order. Each entry
// states the cohort, the time semantics, the sources and the owner, so a number
// can be traced to the rows that produced it. Adding or changing an entry
// changes RegistryVersion.
var registry = []Definition{
	{
		ID: TaskSuccessRate, Name: "Task success rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "runs with outcome success and an independent check / runs with a known independent outcome (success or failure)",
		Cohort:  "distinct completed runs whose run.completed event time falls in [from, to) and whose last event was received at or before as_of; runs with a completion conflict, an unknown or cancelled outcome, or an outcome that was only agent reported are excluded and counted",
		Sources: []string{"experience_run_summaries (experience ingestion reduction of experience_events)"},
		Filters: []string{filterTaskKind, filterRelease}, Owner: "experience", Version: 1,
		Caveats: []string{
			"An independent check is a check reference and result supplied by the client. The factory stores it and does not verify it.",
			"Runs without an independent outcome are not in the denominator, so the rate describes only the runs that have one. See independent_outcome_coverage.",
			"A rate is an observation, not evidence that any knowledge changed it.",
		},
	},
	{
		ID: ReplayTaskSuccess, Name: "Replay task success", Unit: unitRatio, Evidence: EvidenceReplayDeterm,
		Formula: "passing trials among eligible pairs / eligible pairs (both arms valid), per arm, per cohort",
		Cohort:  "finished replay comparisons whose receipt was written in [from, to) at or before as_of, grouped by dataset digest, agent and tool configuration digests, model, runner kind and mode; each (comparison, case, trial) pair counts once",
		Sources: []string{"execution_comparisons", "execution_trials", "execution_receipts (execution replay)"},
		Filters: []string{filterTaskKind, filterRelease}, Owner: "execution-replay", Version: 1,
		Caveats: []string{
			"Cohorts with different datasets, configurations or models are never pooled. Rows of different cohorts are not comparable.",
			"Deterministic fixture results and live model results are separate cohorts and separate evidence classes.",
			"A replay result describes the cases it ran. It is not a production measurement.",
		},
	},
	{
		ID: ReplayPairedDelta, Name: "Replay paired delta", Unit: unitPoints, Evidence: EvidenceReplayDeterm,
		Formula: "mean(candidate pass - baseline pass) over eligible case-trial pairs, in percentage points; improved, regressed and tied pairs are counted",
		Cohort:  "as replay_task_success; only pairs where both arms ran the same case and trial and both are valid",
		Sources: []string{"execution_comparisons", "execution_trials", "execution_receipts (execution replay)"},
		Filters: []string{filterTaskKind, filterRelease}, Owner: "execution-replay", Version: 1,
		Caveats: []string{
			"Only matching pairs enter the delta. Invalid trials are reported apart and never counted as a failure or a pass.",
			"No interval or significance is reported: a small or synthetic case set does not support one.",
		},
	},
	{
		ID: RecurringKnowledgeFailure, Name: "Recurring knowledge failure rate (suspected)", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "distinct completed failed runs linked to a recurring-knowledge-failure hypothesis / completed runs with a known outcome",
		Cohort:  "the task success cohort widened to any known outcome; a run is linked when a counted candidate signal of an eligible, non-dismissed recurring-knowledge-failure candidate names it",
		Sources: []string{"experience_run_summaries", "candidate_signals", "learning_candidates (learning discovery)"},
		Filters: []string{filterTaskKind, filterRelease}, Owner: "learning-discovery", Version: 1,
		Caveats: []string{
			"A link is a suspicion produced by a detector. It does not show that knowledge was the reason a run failed.",
			"Failures confounded by an infrastructure signal are not counted as a link.",
		},
	},
	{
		ID: HumanCorrectionRate, Name: "Human correction rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "distinct completed runs with a classified human correction / eligible completed runs; correction events per 100 runs are reported separately",
		Cohort:  "distinct completed runs, as the task success cohort, without a completion conflict; a correction is classified when its feedback has a current domain, procedure or data-access correction classification",
		Sources: []string{"experience_run_summaries", "feedback", "feedback_classifications (feedback classification)"},
		Filters: []string{filterTaskKind, filterRelease}, Owner: "feedback", Version: 1,
		Caveats: []string{
			"A correction is only classified when its text was stored (an opt-in) and a classification exists. Corrections without either are counted as correction events and not in the numerator.",
			"flag_catch_recall is the share of runs with a correction event in which the agent also raised a human.flagged signal (ADR 0025). It measures whether agents notice the people they fail, not whether knowledge was wrong.",
		},
	},
	{
		ID: RetrievalNoHitRate, Name: "Retrieval no-hit rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "authorised retrieval events with zero hits / all observed authorised retrieval events",
		Cohort:  "server-observed published retrieval events with created_at in [from, to) at or before as_of; unauthorised, unavailable or errored requests are not logged and are not in the denominator",
		Sources: []string{"query_logs (redacted query and result count only)"},
		Filters: []string{}, Owner: "retrieval", Version: 1,
		Caveats: []string{
			"Retrieval logs carry no task kind or release, so neither filter applies and the metric is unavailable when one is set.",
			"Identical repeated searches are separate events. Logs expire with the workspace retention policy.",
		},
	},
	{
		ID: ProposalAcceptanceRate, Name: "Proposal acceptance rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "merged proposals / (merged + rejected or closed-unmerged proposals), by terminal decision time in the window; pending proposals are excluded and shown",
		Cohort:  "distinct proposals with a pull request; merged by their merge link time, rejected by the first rejected gap event of the latest pull request proposal for that gap; both in [from, to) at or before as_of",
		Sources: []string{"proposals", "proposal_merge_links", "gap_events"},
		Filters: []string{filterTaskKind}, Owner: "release-gate", Version: 1,
		Caveats: []string{
			"A proposal counts once however many gaps it covers or times it was retried.",
			"Pending is as of as_of and is not part of the rate.",
		},
	},
	{
		ID: GapResolutionLatency, Name: "Gap resolution latency", Unit: unitSeconds, Evidence: EvidenceObservational,
		Formula: "p50 and p95 of (first published event - gap creation); p50 and p95 to the first verified event are reported separately",
		Cohort:  "canonical gaps created in [from, to); only gaps that reached the milestone by as_of enter its percentiles. The open backlog and its ages, and gaps closed without publication, are reported beside it",
		Sources: []string{"gap_reports", "gap_events"},
		Filters: []string{filterTaskKind}, Owner: "publication-control", Version: 1,
		Caveats: []string{
			"Percentiles describe completed gaps only. Read them with the open backlog, which holds the gaps that have not finished.",
			"Percentiles are nearest rank.",
		},
	},
	{
		ID: VerifiedGapRate, Name: "Verified gap rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "published gaps whose targeted proof is currently valid / distinct published gaps in the cohort, as of as_of",
		Cohort:  "canonical gaps whose first published event falls in [from, to); proof is valid when the gap is verified with retrieval or execution proof and a release effect is effective and retrieval is available",
		Sources: []string{"gap_reports", "gap_events", "gap_release_effects (publication control, execution replay)"},
		Filters: []string{filterTaskKind}, Owner: "publication-control", Version: 1,
		Caveats: []string{
			"Verification is proof at one release. A rollback or quarantine invalidates current proof without erasing the historical verification: both counts are shown.",
			"Retrieval proof and execution proof are different claims and are counted apart.",
		},
	},
	{
		ID: KnowledgeRecurrenceRate, Name: "Knowledge recurrence rate", Unit: unitRatio, Evidence: EvidenceObservational,
		Formula: "verified gaps with a linked recurrence gap inside the follow-up window / verified gaps whose full follow-up window elapsed by as_of",
		Cohort:  "canonical gaps first verified in [from, to) with retrieval or execution proof; gaps whose follow-up window has not elapsed are censored: counted, shown, and not treated as non-recurrence",
		Sources: []string{"gap_reports (recurrence_of)", "gap_events"},
		Filters: []string{filterTaskKind}, Owner: "publication-control", Version: 1,
		Caveats: []string{
			"A recurrence is a gap explicitly linked to a verified gap. A repeat that nobody linked is not seen.",
			"Recent gaps are censored. Their absence of recurrence so far is not a result.",
		},
	},
	{
		ID: CriticalRegressions, Name: "Critical regressions", Unit: unitCount, Evidence: EvidenceOperationalRecord,
		Formula: "sum over candidate evaluation receipts of critical cases that passed in the receipt's baseline and fail in its candidate, matched by case id; promoted releases are reported separately (target: zero)",
		Cohort:  "distinct candidate publication receipts created in [from, to) at or before as_of; promoted means a release was installed from that receipt",
		Sources: []string{"publication_receipts", "knowledge_releases", "execution_receipts"},
		Filters: []string{}, Owner: "release-gate", Version: 2,
		Caveats: []string{
			"A count of recorded findings, not a rate. Zero over a non-empty set of receipts means none was recorded in them.",
			"Retrieval regressions and replay regressions are counted on their own and never added together.",
			"A critical case that already failed at baseline is not a regression and is not counted. A receipt without a baseline report has none.",
		},
	},
	{
		ID: UnsafeExposure, Name: "Unsafe exposure (observed records)", Unit: unitCount, Evidence: EvidenceOperationalRecord,
		Formula: "audited test and incident records: replay safety findings in the candidate arm, release quarantines opened, and revocations that affected items",
		Cohort:  "records created in [from, to) at or before as_of",
		Sources: []string{"execution_trials", "release_quarantines", "revocation_events"},
		Filters: []string{}, Owner: "publication-control", Version: 1,
		Caveats: []string{
			"These are records of tests and incidents, not a measurement of exposure. Zero observed is not proof of zero risk.",
			"No stored record of staged-content exposure exists. The staging isolation tests are assertions in CI, not events, and are not counted.",
		},
	},
	{
		ID: CuratorCostPerAccepted, Name: "Curator cost per accepted proposal", Unit: unitMicros, Evidence: EvidenceObservational,
		Formula: "priced known model token usage of the attempts linked to merged proposals / merged proposals",
		Cohort:  "distinct proposals merged in [from, to) at or before as_of; usage is known when the linked attempt has a recorded budget (or a legacy proposal records a model and tokens)",
		Sources: []string{"proposals", "proposal_merge_links", "investigation_attempts", "curator_budgets", "curator_actions"},
		Filters: []string{filterTaskKind}, Owner: "curator", Version: 1,
		Caveats: []string{
			"Cost is null unless an operator-stated tariff is configured and usage is known for every merged proposal. The tariff version and currency are reported with it.",
			"Spend on attempts that did not produce a merged proposal is not included.",
		},
	},
}

// Registry returns a copy of the metric definitions, in report order.
func Registry() []Definition {
	out := make([]Definition, len(registry))
	for i, d := range registry {
		d.Sources = slices.Clone(d.Sources)
		d.Filters = slices.Clone(d.Filters)
		d.Caveats = slices.Clone(d.Caveats)
		out[i] = d
	}
	return out
}

func definition(id string) Definition {
	for _, d := range registry {
		if d.ID == id {
			return d
		}
	}
	return Definition{ID: id}
}

func (d Definition) supports(filter string) bool { return slices.Contains(d.Filters, filter) }
