# Learning effectiveness metrics (KF-36)

The learning metrics report says how the factory's loop and the agents that use it are doing, measured from stored events and receipts. It is not a count of documents or pull requests. It is read-only, computed on demand, and has no table of its own: migration 022 only adds indexes.

A metric is an observation. It is not proof of causality. A rate that moves between two windows says what changed, not why, and no figure here says that a piece of knowledge improved a production outcome. A controlled replay result describes the cases it ran, with one runner and one configuration. Read the numbers with their sample sizes, statuses and caveats, which are part of every row.

## Get a report

```bash
# HTTP: curator or reviewer credential. The workspace is the credential's.
curl -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8080/v1/metrics/learning?from=2026-11-01T00:00:00Z&to=2026-12-01T00:00:00Z&task_kind=payment-reconciliation"

# CLI: needs operator.actor_id in the config. The export is audited.
kfactory metrics learning --from 2026-11-01T00:00:00Z --to 2026-12-01T00:00:00Z --format markdown
```

| Parameter | Meaning |
|---|---|
| `from`, `to` | RFC 3339, any offset, resolved to UTC. The window is half-open, `[from,to)`. Default: the 30 days before now. Only `from` gives 30 days from it, only `to` the 30 days before it. At most 90 days. |
| `task_kind` | Exact match. `unknown` selects runs and gaps that have no task kind. A prefix never matches. |
| `release` | An exact recorded run revision (a lower-case commit SHA of 7 to 64 digits, or `unknown`). It also keeps only replay comparisons of that release. Attribution is by the revision each run recorded, never by the active pointer. |
| `breakdown` | `task_kind` or `release`. Splits the run-based metrics. A group with a denominator below `metrics.suppress_breakdown_below` is suppressed and counted. |

Errors are the V2 shape, `{"code","message","request_id"}` plus the legacy `error`: `400` with `invalid_range`, `range_too_large` or `invalid_filter`; `401`; `403 forbidden` for an agent credential or a workspace mismatch; `404` for a credential of another workspace; `503 metrics_unavailable` when the store cannot answer. A report is never partial and never a set of zeros: if a figure cannot be measured it is null with a reason, and if nothing can be measured the request fails.

## Reading a row

Every metric row has `value`, `unit`, `numerator`, `denominator`, `sample_size`, `status` and, when the status is not `ok`, a stable `reason`.

| Status | Meaning |
|---|---|
| `ok` | The denominator is at least the configured minimum. The value may be read as measured. |
| `insufficient-data` | Either the denominator is zero (value is `null`, reason `zero_denominator`), or the cohort is smaller than `metrics.min_sample` (20 by default, `min_replay_pairs` 10 for replay), and the value is shown for inspection and is not a trend. Other reasons: `no_receipts_in_window`, `no_comparable_cohort`, `usage_incomplete`. |
| `unavailable` | This request cannot be measured: a filter the source cannot honour (`filter_not_applicable`) or no tariff (`no_tariff_configured`). The value is `null`. A filter is never silently dropped. |

A null is never zero. A zero numerator over a real denominator is a measured zero. Counts are of distinct canonical runs, gaps, proposals and comparisons: a run delivered twice, a retried proposal and a duplicate gap are each counted once.

The report states its own limits: `definitions` holds each metric's formula, cohort and time semantics, sources, owner and caveats, `data_completeness` holds the coverage counters, and `notes` holds the reading rules.

## Time semantics

- **Window** is by event time: the completion of a run (`run.completed`), the creation of a gap, the receipt time of a comparison, the merge link time of a proposal, the first published or verified event of a gap.
- **Received-time cutoff** is `as_of`. A run with an event received after `as_of` is a late arrival: excluded and counted in `late_arrivals_excluded`. Recomputing the same window later, with a later `as_of`, can therefore revise a report, and the report says so. The HTTP route and the CLI use the current time. A caller that holds a clock (a test, KF-38) sets `Params.AsOf` to recompute a report exactly.
- **Retention.** Event-level data expires with the workspace retention policy. When the window starts before the retention floor (`as_of` minus `retention_days`), `data_completeness.retention.window_starts_before_floor` is true and the figures that read expiring data carry a caveat.
- The report is one read-only `REPEATABLE READ` transaction under row-level security, so every figure sees the same state, with a statement timeout and a fixed number of queries (`query_budget`).

## The metrics

| ID | Evidence | What it is |
|---|---|---|
| `task_success_rate` | observational | Runs with outcome success and an independent check / runs with a known independent outcome. Unknown, cancelled, conflicting and agent-reported-only runs are excluded and counted, and `independent_outcome_coverage` says how much of the cohort that leaves. The check is a client-supplied reference: the factory stores it and does not verify it. |
| `replay_task_success` | controlled replay | Passing trials among eligible pairs / eligible pairs, per arm, per cohort. |
| `replay_paired_delta` | controlled replay | Mean of (candidate pass - baseline pass) over eligible case-trial pairs, in percentage points, with improved, regressed and tied counts. Invalid pairs are reported apart. |
| `recurring_knowledge_failure_rate` | observational | Failed completed runs linked to a recurring-knowledge-failure hypothesis / completed runs with a known outcome. A suspected link: it does not show that knowledge was the reason a run failed. |
| `human_correction_rate` | observational | Runs with a classified human correction / eligible completed runs, plus correction events per 100 runs. Needs stored correction text and a classification. |
| `retrieval_no_hit_rate` | observational | Server-observed published retrievals with zero hits / all observed. Neither filter applies. |
| `proposal_acceptance_rate` | observational | Merged / (merged + rejected or closed-unmerged), by terminal decision time. Pending proposals are excluded and shown. |
| `gap_resolution_latency` | observational | p50 (headline) and p95 from gap creation to first published, and to first verified, nearest rank, of completed gaps only, with the open backlog, its ages and the gaps closed without publication. |
| `verified_gap_rate` | observational | Published gaps whose targeted proof is valid now / published gaps. Historical verification, invalidated, inactive and legacy-unverified gaps and proof kinds (retrieval, execution) are shown apart. |
| `knowledge_recurrence_rate` | observational | Verified gaps with a linked recurrence gap inside the follow-up window (30 days) / verified gaps whose window elapsed. Recent gaps are censored: counted and shown, never treated as non-recurrence. |
| `critical_regressions` | operational record | Critical regressions in candidate evaluation receipts (a critical case that passed in the receipt's baseline report and fails in its candidate report; a case that already failed at baseline is not counted), and separately in promoted releases (target: zero). Replay regressions are counted on their own. The receipt's stored `CriticalRegressions` key is the count of failing critical cases (`evaluations.Report.CriticalFailures`) and is not used by this metric. |
| `unsafe_exposure` | operational record | Replay safety findings in the candidate arm, release quarantines opened and revocations that affected items. Records of tests and incidents, not a measurement of exposure. Zero observed is not proof of zero risk. No stored record of staged-content exposure exists. |
| `curator_cost_per_accepted` | observational | Priced known token usage of attempts linked to merged proposals / merged proposals. Null without a tariff and without known usage for every merged proposal. Reports the tariff version and currency. |

**Replay cohorts.** One row per cohort (dataset digest, agent configuration digest, tool configuration digest, model, runner kind, mode) and, for success, per arm. Cohorts are never pooled and a delta uses matching pairs only. Deterministic fixture results are `controlled-replay-deterministic`, live model results `controlled-replay-live`. A fixture cohort is synthetic: no interval or significance is computed.

## Interpreting and acting

- Use `status` first, then the sample size, then the coverage and the caveats.
- Compare two windows only when they have the same filters, registry version and config digest, and read the difference as a difference, not as a reason. Replay is the controlled comparison. For a before/after claim, run `kfactory eval replay` on the same dataset and configuration.
- No automatic decision should be taken from a metric. Suggested starting guardrails are goals, not measurements: no critical regression in a promoted release, no recorded exposure incident, and no accepted change without an evidence receipt. The report measures the first two directly. Rate improvements are baseline-dependent and are not a universal service level.
- The fixture report is synthetic. `examples/banking/tests/metrics-fixture.json` holds invented rows whose expected values are calculated by hand, and `schemas/examples/learning-metrics.json` is the report they produce. Neither is a measurement of a real system.

## Configuration

```yaml
metrics:
  min_sample: 20            # runs, gaps, proposals or events for a rate to count as a trend
  min_replay_pairs: 10
  follow_up_days: 30        # knowledge recurrence follow-up
  suppress_breakdown_below: 5
  query_timeout: 5s         # per statement, at most 30s
  tariff:                   # optional. Without it cost is unknown.
    version: price-2026-11
    currency: USD
    input_micros_per_1k: 3000
    output_micros_per_1k: 15000
```

## Operational counters

Separately from the report, the processes keep low-cardinality counters that reset on restart: report requests, experience events and rejections, classified runs by detector reason and replay comparisons by mode and outcome. Each label has a fixed set of values, and anything else is recorded as `other`, so a workspace, actor, run or text can never become a label. They are off by default. Set `AKF_METRICS_ADDR` (for example `127.0.0.1:9100`) on `factoryd` or `factory-worker` to serve `GET /metrics`. A non-loopback address is refused unless `AKF_METRICS_TOKEN` is set, and then every scrape needs `Authorization: Bearer <token>`. Counters are a view of one process, not a record. The record is the report.

## Privacy and audit

The report holds counts, ratios, digests, versions and fixed wording. It holds no run, actor, gap or proposal identifier, no prompt, no source text and no correction text. Only a curator or reviewer reads it, because an aggregate over every agent's runs would let an agent infer what other agents did. Small breakdown groups are suppressed. Every read and every CLI export is audited with the window, the filters, the format and the count of rows by status, and with no value.

## Upgrade

Migration 022 is index-only, additive and idempotent, and migration 021 is reserved for KF-37 and is absent. There is no rollback step: the indexes are harmless to leave. Run it with the installer connection like any migration. Nothing changes for an existing workspace until someone asks for a report.

## Troubleshooting

| Symptom | Cause |
|---|---|
| Every run metric is null with `zero_denominator` | No run completed in the window, or experience ingestion is off. Check `data_completeness.runs`. |
| `task_success_rate` is tiny while runs are many | Few runs carry an independent check. Look at `independent_outcome_coverage`. |
| `human_correction_rate` stays at zero while corrections exist | The correction text is not stored (it is an opt-in) so no feedback was classified. The caveat names the count of unclassified correction runs. |
| A figure changed after a recompute | A late arrival, or retention removed older events. Compare `late_arrivals_excluded` and the retention block. |
| `503 metrics_unavailable` | The database could not answer within the statement timeout, or the audit record could not be written. No report is returned. |
| A metric is `unavailable` with `filter_not_applicable` | The source of that metric has no task kind or release (retrieval logs, publication receipts, incidents). |

## Limits

- Percentiles are nearest rank over completed gaps and are not intervals.
- The proposal rejection time is the first rejected gap event of the latest pull request proposal for a gap. A superseded proposal that was never decided stays pending.
- Independent outcome checks are not verified by the factory.
- `unsafe_exposure` has no source of observed production exposure. It counts audited test and incident records.
- Retrieval logs carry no actor, task kind or release, and expire with retention.
- Cost excludes attempts that did not produce a merged proposal and needs an operator-stated tariff.
- The report is computed on demand over a bounded window. If a measured need arises, materialising it must keep a report reproducible.
