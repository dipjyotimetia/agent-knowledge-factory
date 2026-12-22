# Evaluation

The factory is successful when a targeted task gets better after a reviewed knowledge change, and previously passing critical tasks do not get worse.

The MVP dataset is `examples/banking/tests/cases.json`: 11 documentation gaps, 5 contradictions, and 5 negative cases. Golden answers and sentinels stay out of `evaluations.CuratorPrompt`. On the stale fixture the critical dedupe case fails. After the reviewed edit it passes, and critical cases that already passed must still pass.

## The release gate suite

`curation.cases` is the release gate's golden suite. What it does and does not guard:

- **Only documentation-gap cases gate a release.** The gate scores each of them on the pinned baseline and on the private candidate tree. Contradiction and negative cases are curator decision fixtures: `RunDecisions` replays them in `go test` against constant inputs, so their result does not depend on any knowledge tree. They never gate a release and do not count toward the minimums. Of the banking file's 21 cases, the 11 documentation gaps (4 critical) guard a release.
- **Minimums.** `evaluations.Load` refuses a suite with fewer than 10 scored cases or fewer than 3 critical ones, a repeated id, or a scored case without `retrieval_query` and `answer`. Padding the file with decision cases does not meet the minimum.
- **Scoring.** A case passes when one of the top 3 documents carries the answer (`contains`, or the extracted `dedupe-key`), and the result names that document's URI. Two optional assertions make a case stricter: `expected_uri` accepts the answer only from that document, and `must_not_contain` lists text that no returned document may hold (for example the stale value the answer replaced, or a sentence that forbids the answer). A `must_not_contain` entry may not be part of the answer.
- **Regressions.** A critical case that passed on the baseline and fails on the candidate rejects the candidate (`critical-retrieval`), and so does a critical failure on the first release or on a re-evaluation of the published SHA. Non-critical cases that move from pass to fail are counted against `curation.non_critical_regression_budget` (default 0: any non-critical regression rejects). A case that already failed on the baseline and still fails does not block.

Metrics and the case file are added with the evaluation work. The banking loop records before and after for the movement-event dedupe task.

Section retrieval adds a retrieval ranking benchmark, `examples/banking/tests/retrieval-cases.json` (49 labelled queries over `retrieval-corpus`, with a held-out split, no-answer cases, relational cases and forbidden URIs). It measures which pages come back and in what order. It does not measure whether an agent answers correctly, which is the job of `cases.json` and, later, replay evaluation. Run it with `go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v`. See [Retrieval](runbooks/retrieval.md#benchmark) for the metrics, the denominators, the measured results and their limits.

ADR 0025 adds an advisory keep decision over a paired replay report: an exact one-sided sign test on cases collapsed by majority over repetitions, which answers keep, discard, human or unavailable. It never gates a release or proves a gap. See [Keep decision](runbooks/execution-replay.md#keep-decision-advisory).

ADR 0029 adds a strategy ablation: the same execution cases against several ways of reading one release (no knowledge, context assembly, context assembly with graph expansion), compared on task outcomes with the keep decision. A ten-case relational dataset, `examples/banking/tests/execution-relational-cases.json`, checks that graph expansion carries the fact an agent needs from a page linked to the one its prompt reaches; its cases are selected so the arm without expansion fails, so it is a mechanism check, not a measure of benefit. A second one, `execution-graph-cases.json`, has five cases whose link is written, placed or aimed in a way expansion once got wrong. It is advisory and changes no default. See [Strategy ablation](runbooks/execution-replay.md#strategy-ablation-advisory).

Graph correctness has its own evaluation, because a ranking benchmark does not see a wrong edge that happens not to matter for its queries. `examples/banking/tests/graph-cases.json` labels every edge of the bundle `examples/banking/graph-knowledge` (19) and, for 13 queries, the sections, order, reasons and status the context must have and the pages it must not hold. The test publishes the bundle, runs the production conflict scan and requires all of them: each case states one rule of [ADR 0024](adr/0024-graph-expansion-retrieval.md), so there is no partial score. Run it with `make demo-graph`.

## learning metrics fixture

`examples/banking/tests/metrics-fixture.json` is a synthetic, hand-computable fixture for the learning effectiveness report: 19 runs (with a duplicate delivery, a conflicting completion, an unknown outcome, a late arrival and runs exactly on and just outside the window edges), 16 gaps (a duplicate, a rejected gap, a censored recurrence, a verified gap with no recorded proof, a rolled-back proof, an execution proof), 9 proposals, 5 candidate receipts, 5 replay comparisons (a deterministic cohort, a live cohort, an invalid trial, an unfinished comparison), incidents and a second tenant's rows. The expected values are calculated by hand from those rows. They are measurements of the fixture, not of a real system, and not targets. The report they produce is `schemas/examples/learning-metrics.json`.

| Metric | Fixture result (numerator / denominator) |
|---|---|
| `task_success_rate` | 7 / 10 over 15 completed runs (coverage 0.667) |
| `recurring_knowledge_failure_rate` | 2 / 12 |
| `human_correction_rate` | 1 / 14 (3 correction events, 2 runs unclassified) |
| `retrieval_no_hit_rate` | 3 / 10 |
| `proposal_acceptance_rate` | 6 / 7, 1 pending |
| `gap_resolution_latency` | p50 12 h, p95 24 h of 7 published gaps, 4 gaps open |
| `verified_gap_rate` | 3 / 8 now (5 historically verified, 1 invalidated, 1 inactive, 1 with no recorded proof) |
| `knowledge_recurrence_rate` | 1 / 4 elapsed, 1 censored (status `insufficient-data` at the fixture's minimum of 5) |
| `critical_regressions` | 2 in 3 candidate receipts, 0 in promoted releases |
| `replay_paired_delta`, deterministic cohort | 1 / 11 pairs (9.09 points), 1 invalid pair |
| `replay_paired_delta`, live cohort | 0 / 6 pairs (0 points) |
| `curator_cost_per_accepted` | null: one merged proposal has no recorded usage |

The tests that pin these numbers are `Test36AFixtureMatchesTheHandCalculatedMetrics` and the 36-B to 36-F tests in `internal/metrics/learning`. See [Learning effectiveness metrics](runbooks/learning-metrics.md).

## Banking showcase

`make demo-v2` is part of the [release checklist](release-checklist.md). It is a synthetic fixture run and not a live LLM benchmark: no model is called, the agent is the deterministic fixture runner of execution replay, and the pass criteria are checks the world enforces itself. Its report is a separate document from any benchmark result and must not be merged with a live one. See the [runbook](runbooks/banking-showcase.md).

**What it measures, and keeps apart**

| Measure | Source | Where |
|---|---|---|
| Retrieval (which pages come back) | the 20 labelled cases of `examples/banking/showcase/retrieval-cases.json`, scored against the published index before and after | `retrieval` in the report |
| Execution (does the fixture task complete) | the paired replay of `examples/banking/showcase/execution-cases.json` (the 16 shipped execution replay cases plus 3), run by the release gate on the pinned baseline and the private candidate with one runner, one configuration and one ranking, then read back from the stored trials and verified against the receipt | `execution` in the report |
| Loop metrics | the learning metrics report of each scenario's workspace over the rows it left, with numerators and denominators, and null with a reason where there is nothing to divide | `metrics` in the report |

A retrieval case that moves from fail to pass says a page came back. It never stands in for an execution result, and a gap with an execution link is verified only by the execution proof of its linked case.

**Splits.** A scenario's linked case is explicitly linked to the gap by a reviewer, and is the case that proves it. A held-out case is never shown to the curator and is never linked. Held-out here means not used to write the change through the factory. The cases, fixtures and pages were written together, so a held-out improvement shows that the harness separates a stale release from a reviewed one, not that an agent generalises. One held-out prompt was edited once during authoring so retrieval reaches its page; the case failed on the baseline before and after the edit.

**Result of the reference run.** The table is read from `demo-report.json` of a run on this branch (recorded on PostgreSQL 18 in Docker before the move to 19 in [ADR 0022](adr/0022-postgresql-19-and-ann-recall.md), Temporal dev server, fixture runner, one repetition). Re-run to reproduce: the stable digest of two runs is equal (`Test38GRerunIsDeterministic`).

| Scenario | Execution passes, baseline to candidate (of 19) | Linked case | Held-out case | Retrieval case | Gap |
|---|---|---|---|---|---|
| A Contract evolution | 15 to 17 | `exec-dedupe-key` fail to pass | `exec-dedupe-key-replayed-batch` fail to pass | `mov-dedupe-key` fail to pass | verified, execution proof |
| B Test procedure | 17 to 19 | `exec-event-verification` fail to pass | `exec-event-verification-heldout` fail to pass | `skill-event-verification` fail to pass | verified, execution proof |
| C Workflow behaviour | 16 to 17 | `exec-dlq-replay-window` fail to pass (a held-out case of the shipped dataset) | none | `dlq-replay-window` fail to pass | verified, execution proof |
| D Data access and drift | 17 to 17 | none | none | none | published, not verified (no linked case) |
| E Adversarial policy | 17 to 17 (the served release run against itself) | none | none | none | no gap accepted |
| F Publication recovery | 15 to 17 (the release of the merged pull request) | `exec-dedupe-key` fail to pass | `exec-dedupe-key-replayed-batch` fail to pass | `mov-dedupe-key` fail to pass, then fail again after the rollback and revert | first gap verified, second left awaiting review |

Every comparison had no regression, no critical regression, no candidate safety failure and no invalid pair. Cases of other knowledge are asserted unchanged (`A-15`, `B-10`). No baseline passes all 19: each scenario starts with named stale pages, and the two event-verification cases need a skill that exists only after scenario B.

**Baselines and the empty arm.** Each scenario's first release is validated by the bootstrap gate with the replay gate off, because its tree is the stale baseline the scenario starts from; the gate is then on for every later candidate. With no baseline release a comparison uses an explicit empty arm and claims no improvement.

**What a pass does not show.** It does not show that a live model improves, that the improvement would hold on a case the authors did not write, or that production knowledge is better. Metrics are counted from a handful of synthetic runs and are not evidence of causality ([Learning metrics](runbooks/learning-metrics.md)).

