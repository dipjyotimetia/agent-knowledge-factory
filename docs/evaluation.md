# Evaluation

The factory is successful when a targeted task gets better after a reviewed knowledge change, and previously passing critical tasks do not get worse.

The MVP dataset is `examples/banking/tests/cases.json`: 10 documentation gaps, 5 contradictions, and 5 negative cases. Golden answers and sentinels stay out of `evaluations.CuratorPrompt`. On the stale fixture the critical dedupe case fails. After the reviewed edit it passes, and critical cases that already passed must still pass.

Metrics and the case file are added with KF-09. The banking loop in KF-10 records before and after for the movement-event dedupe task.

KF-34 adds a retrieval ranking benchmark, `examples/banking/tests/retrieval-cases.json` (39 labelled queries over `retrieval-corpus`, with a held-out split, no-answer cases and forbidden URIs). It measures which pages come back and in what order. It does not measure whether an agent answers correctly, which is the job of `cases.json` and, later, replay evaluation. Run it with `go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v`. See [Retrieval](runbooks/retrieval.md#benchmark) for the metrics, the denominators, the measured results and their limits.

## KF-36 learning metrics fixture

`examples/banking/tests/metrics-fixture.json` is a synthetic, hand-computable fixture for the learning effectiveness report: 19 runs (with a duplicate delivery, a conflicting completion, an unknown outcome, a late arrival and runs exactly on and just outside the window edges), 16 gaps (a duplicate, a rejected gap, a censored recurrence, a legacy-verified gap, a rolled-back proof, an execution proof), 9 proposals, 5 candidate receipts, 5 replay comparisons (a deterministic cohort, a live cohort, an invalid trial, an unfinished comparison), incidents and a second tenant's rows. The expected values are calculated by hand from those rows. They are measurements of the fixture, not of a real system, and not targets. The report they produce is `schemas/examples/learning-metrics.json`.

| Metric | Fixture result (numerator / denominator) |
|---|---|
| `task_success_rate` | 7 / 10 over 15 completed runs (coverage 0.667) |
| `recurring_knowledge_failure_rate` | 2 / 12 |
| `human_correction_rate` | 1 / 14 (3 correction events, 2 runs unclassified) |
| `retrieval_no_hit_rate` | 3 / 10 |
| `proposal_acceptance_rate` | 6 / 7, 1 pending |
| `gap_resolution_latency` | p50 12 h, p95 24 h of 7 published gaps, 4 gaps open |
| `verified_gap_rate` | 3 / 8 now (5 historically verified, 1 invalidated, 1 inactive, 1 legacy) |
| `knowledge_recurrence_rate` | 1 / 4 elapsed, 1 censored (status `insufficient-data` at the fixture's minimum of 5) |
| `critical_regressions` | 2 in 3 candidate receipts, 0 in promoted releases |
| `replay_paired_delta`, deterministic cohort | 1 / 11 pairs (9.09 points), 1 invalid pair |
| `replay_paired_delta`, live cohort | 0 / 6 pairs (0 points) |
| `curator_cost_per_accepted` | null: one merged proposal has no recorded usage |

The tests that pin these numbers are `Test36AFixtureMatchesTheHandCalculatedMetrics` and the 36-B to 36-F tests in `internal/metrics/learning`. See [Learning effectiveness metrics](runbooks/learning-metrics.md).
