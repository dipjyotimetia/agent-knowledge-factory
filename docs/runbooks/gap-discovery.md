# Proactive gap discovery (learning discovery)

Discovery turns repeated, knowledge-related failures in experience events into ordinary gaps, without waiting for an agent to report one. It is a hypothesis generator. A candidate is never evidence, never approved knowledge and cannot publish, call a source or open a proposal. Every gap it files goes through the same intake, investigation queue, evidence gates and human review as any other gap. A critical gap that an agent reports explicitly keeps its immediate intake path.

Discovery is **off by default** and requires experience ingestion.

## Enable and disable

```yaml
experience:
  enabled: true
learning:
  discovery_enabled: true       # default false; requires experience.enabled
  interval: 15m                 # how often the worker evaluates the stream (1m to 24h)
  window: 168h                  # rolling evidence window (1h to 720h)
  expiry_grace: 24h             # a candidate outlives its newest signal by window + grace
  threshold: 3                  # distinct failed runs, same signature (2 to 100)
  correction_threshold: 2       # distinct runs with a human correction of the same scoped type
  min_distinct_actors: 1        # distinct actors that must contribute
  max_candidates_per_scan: 100  # lowers the 100 ceiling, never raises it
  max_new_gaps_per_day: 20      # lowers the 20 ceiling, never raises it
```

- The worker registers `DiscoverLearningWorkflow` and creates the schedule `akf-discovery-<workspace>` (skip overlap) only when `discovery_enabled` is true and `AKF_PAUSE_INTAKE` is off. While `AKF_PAUSE_INTAKE` is on (`1`, `true`, `yes` or `on`) a scan still records candidates but dispatch creates no gap.
- To stop discovery, set `discovery_enabled: false` and restart the worker. Delete the schedule with `temporal schedule delete --schedule-id akf-discovery-<workspace>`. A schedule is created once, so changing `interval` also means deleting it first. Stored candidates and links stay until retention.
- `factoryd` serves `GET /v1/learning-candidates` only while discovery is enabled. `kfactory learning list|show|status` read stored data whatever the flag says.

## What counts

A run is the unit. Retries, repeated tool failures and multiple spans of one run never count twice: the count is distinct `run_id`s. Only terminal runs without a conflict can be failed runs. A run with no `run.completed` is in progress, never failed.

| Signal (reason) | Detector kind | Evidence |
|---|---|---|
| `retrieval_empty` | `retrieval-miss` | A failed run with a tool or run error code classed as an empty retrieval (`no_results`, `empty_result`, `zero_results`, `retrieval_miss`, ...). The entity is `none`, so misses aggregate per task kind. |
| `stale_ref` | `recurring-knowledge-failure` | A failed run that cited knowledge (`knowledge.used`, else `knowledge.retrieved`) and hit a stale or wrong guidance error code (`stale`, `outdated`, `obsolete`, `deprecated`, `superseded`, or `wrong`/`incorrect`/`bad`/`invalid`/`mismatch` with `guidance`/`procedure`/`policy`/...). One signal per cited entity, at most 3. |
| `check_failed` | `recurring-knowledge-failure` | A failed run whose outcome came from an independent check (experience ingestion `outcome_source=independent_check`) that failed while the run cited knowledge. |
| `human_correction` | `human-correction` | A run with a `human.corrected` event, whatever its outcome. The scoped type is task kind plus the cited entity. The detector never reads the correction text. With feedback classification on (the worker wires it whenever discovery is on), a correction whose stored text classified as anything other than a durable workspace correction (a preference, a task note, a temporary exception, unknown or queued) does not count, and a correction with no stored text counts as before. Durable feedback from other channels, and any feedback a reviewer attested, reaches the same candidates through the `feedback-correction` detector (task scope `feedback`). See [Human feedback](../operations-guide.md#human-feedback-kf-29). |
| `human_flag` | `human-flag` | A run with a `human.flagged` event (ADR 0025), whatever its outcome: the agent saw the person re-ask, show frustration or report knowledge wrong or missing. The scoped type is task kind plus the cited entity (`none` if the run cited nothing); the flag itself names no knowledge. Many flags in one run count once. A flag in a run with an infrastructure error is recorded and not counted. Its policy is fixed: threshold 3 distinct runs and at least 2 distinct actors, even when `min_distinct_actors` is 1 (a higher workspace value still applies), and no `threshold` or `correction_threshold` setting changes it. It reaches gap intake only through this outbox and its daily quota. |
| `tool_infra` | none | Timeout, network, authentication, rate limit, environment outage. Never evidence about knowledge. |
| `outcome_unknown` | none | A failed, cancelled or unknown run with no recognised signal. A failure after retrieval alone is correlation, not causation. |

Error codes are classified by whole tokens, and an infrastructure token wins over a knowledge token (`stale_cache_timeout` is infrastructure). Codes the policy does not know are unknown and non-actionable. The code lists are in `internal/learning/classify.go`. An agent supplies a code. It never supplies the class or the severity.

**Ambiguity.** A `retrieval_empty` or `check_failed` signal in a run that also had an infrastructure error is recorded but not counted, and the candidate carries `tool_infra` and `mixed_failures`. A late event that adds an infrastructure error to a run flips the stored signal to uncounted. Infrastructure and unknown failures alone create no candidate at all and appear only in the classification counters.

## Candidates

A candidate is keyed by a stable `signature`: SHA-256 over kind, task kind, failure class, knowledge entity and observed release. It has no run ID or message. Two entities, two task scopes or two releases are separate candidates, whatever the error token. The `family` is the same hash without the release. It links a new candidate to an earlier one (`prior_candidate_id`) for recurrence history, and keeps each release's evidence separate.

Status: `observed` (below threshold or ambiguous), `eligible` (threshold met), `linked` (gap link recorded), `dismissed` (operator decision) and `expired`. Eligibility needs `distinct_run_count >= threshold` and `distinct_actor_count >= min_distinct_actors`. A candidate stays eligible once decided, even if older signals later leave the rolling window.

`score = min(5, distinct_runs) * 10 + severity_weight + correction_weight` with severity `high` 20, `medium` 10, `low` 0 and correction weight 10 when at least one counted run also had a correction. Severity comes from detector policy (`stale_ref` high, others medium). Score orders work and breaks ties by signature. It is not a probability.

Every candidate read (`GET /v1/learning-candidates`, `kfactory learning candidates`) also carries two derived labels (ADR 0025, `internal/learning/finding.go`). They are computed on read, stored nowhere and do not change eligibility:

- `finding_kind`: `workflow` (procedure opportunity), `domain` (retrieval miss, recurring knowledge failure, human correction, drift, claim conflict), or `dropped` (tool misuse, which is handed off, and any dismissed or expired candidate). `standard-work` and `preference` are reserved: no candidate carries them yet, because the cross-task grouping that would yield standard work does not exist and local feedback such as a user preference never becomes a candidate.
- `support`: `distinct_actors`, `flagged` (a counted run had a human correction), `source_backed` (drift or a claim conflict), `check_failed` (an independent check failed) and `score`, which is the actor count plus one per true flag. Like `score` it orders work and is not a probability.

Signals older than the rolling window are ignored (counted as `signals_out_of_window`). A late event inside the window is evaluated because the scan re-reads every run that a new event touched.

## Scan, checkpoint and dispatch

`DiscoverLearningWorkflow(workspace)` runs on the schedule. It makes at most 5 scan calls, then dispatches, then expires, and continues as new while unread events remain (at most 50 scan calls per chain). All I/O is in activities.

- **Scan.** Pages `experience.Store.ListEvents` by `(received_at, id)`, at most 10 pages per call. Each page is one transaction that writes candidates, signals, audit records and the checkpoint together. A crash repeats at most one page. Replaying a page changes nothing, because an event attaches to a signature once. Two scanners race on an advisory lock and the loser retries. At most `max_candidates_per_scan` candidates are touched per call. The checkpoint then stops before the first unevaluated run.
- **Outbox.** Dispatch claims eligible candidates of gap-creating kinds, highest score first and then by signature, up to the remaining daily quota. The claim, the candidate's `linked` status and the quota slot commit in one transaction. The gap is then created through `gaps.Service` with `client_event_id=candidate:<id>` and the synthetic actor `detector`, so a retry returns the same gap. The investigation starts through the canonical queue (`AttemptStarter`). A crash at any step is recovered by the next dispatch. Five failed attempts, or a permanent rejection, park the link as `failed` for an operator.
- **Quota.** At most `max_new_gaps_per_day` links per rolling 24 hours. Excess stays `eligible`: it is the backlog, visible in `kfactory learning status` and `list --status eligible`, never dropped.
- **Gap content.** Fixed text plus typed values: task kind, the knowledge URI, release and run count. It is labelled "Automated detector hypothesis, not a confirmed cause." It never contains correction text, tool arguments, run IDs or actors. A candidate whose family has an earlier gap in state `verified` sets `gap_reports.recurrence_of` to that gap and records the `GapEffective` reason. The earlier gap is never reset.
- **Other kinds.** `repeated-tool-misuse` never creates a gap here: it reaches `eligible` and waits for learning metrics. `drift` does the same unless `learning.drift_creates_gap` is on. `procedure-opportunity` creates gaps only when `learning.procedure_mining_enabled` is on (see [Procedure mining](procedure-mining.md)).

## Dismissal and expiry

```bash
kfactory learning list --config c.yaml --status eligible
kfactory learning show <id> --config c.yaml
kfactory learning dismiss <id> --config c.yaml --reason known-issue --note "expected during migration" --yes
kfactory learning status --config c.yaml
```

Dismissal is an operator action: `operator.actor_id` and the `akf_operator` database role (`AKF_OPERATOR_DATABASE_URL`). A database trigger refuses the status change on any other connection and refuses to reopen a dismissed candidate. Reasons: `duplicate`, `expected-behaviour`, `infrastructure`, `known-issue`, `not-actionable`, `other`, `out-of-scope`. Only `observed` and `eligible` candidates can be dismissed. Dismissal and expiry write an audit record each (`learning-candidate-dismissed`, `learning-candidate-expired`).

The same events never reopen a dismissed or expired candidate. Genuinely new evidence starts a successor linked by `prior_candidate_id` that has to reach the threshold on its own. A candidate with no new signal for `window + expiry_grace` expires. A candidate with a gap link never expires and is never deleted: it is the receipt for the gap. Retention deletes unlinked candidates older than `workspace.retention_days`, with a counts-only audit record.

## HTTP

`GET /v1/learning-candidates?status=&kind=&cursor=&limit=` and `GET /v1/learning-candidates/{id}` need a `curator` or `reviewer` token. Agents get `403`. Pages use a `(created_at, id)` cursor, at most 100. Disabled answers `503 learning_disabled`, another workspace's caller `404`. Responses are [`schemas/learning-candidate.schema.json`](../../schemas/learning-candidate.schema.json): identifiers, enumerated reasons and counts. No route starts a scan or creates a gap.

## Metrics

`kfactory learning status` prints checkpoint position, `detector_lag_seconds` (age of the oldest unread event), unread event count, candidates by status and kind, links by state, the eligible backlog, gaps in the last 24 hours, remaining quota and cumulative work counters. `classified_<reason>` separates knowledge reasons from `classified_tool_infra` and `classified_outcome_unknown`. Counters are stored in `detector_checkpoints.counters`. A run that is touched again is classified again, so they measure work, not unique runs. They carry no run, actor or payload label, and are not evidence of causality.

## Security notes

- Workspace and the `detector` identity come from the worker's trusted configuration. `detector` is reserved: a token, stdio binding, trace owner or operator cannot use it, so a client cannot share its idempotency namespace.
- Candidates, signals, links and checkpoints carry `workspace_id` with forced row-level security. Another workspace's candidate is a 404.
- Repeated attacker-generated signals can create review load. Controls: the distinct-run count, `min_distinct_actors`, the per-scan and daily quotas, the operator backlog and normal human review of every proposal. The observed release is a client claim and splits signatures, so a client can fan candidates out, bounded by the scan cap and the daily quota.
- Run, correction and tool text never enter a candidate. Task kind and entity are re-checked against identifier and `kb://` patterns before they reach gap text.

## Enable

The tables `detector_checkpoints`, `learning_candidates`, `candidate_signals` and `candidate_gap_links`, with forced row-level security and the dismissal guard trigger, are part of the baseline schema. `GrantAppRole` grants the runtime role access. To turn discovery off, set `learning.discovery_enabled: false`.

1. Apply the schema with the installer connection (`factoryd` does this on start when `AKF_INSTALLER_DATABASE_URL` is set).
2. Confirm experience ingestion works (`kfactory experience stats`).
3. Set `learning.discovery_enabled: true` and restart the worker. Run `kfactory learning scan` and `status` to see candidates before the first dispatch if you want to review them.

## For downstream stages

`internal/learning` and `internal/learning/discovery` are the single candidate-to-gap mechanism. To add a detector kind (procedure mining, source drift, knowledge conflicts, learning metrics):

1. Implement `learning.Detector` (`Name`, pure `Detect(learning.Run) []learning.Signal`). A signal carries a `Kind`, `Reason`, task, entity, release, run, actor, the evidencing event ID and `Counted`. Use `learning.SafeTask`, `SafeEntity` and `SafeRelease`.
2. Declare a `learning.KindSpec` (`CreatesGap`, `Handoff`, `Threshold`). A kind that does not create a gap stays `eligible` for its owner, who reads `learning_candidates`.
3. Append the detector to `discovery.Service.Detectors` and adjust `Kinds`. The scanner, checkpoint, quota, outbox, dismissal and expiry are shared. A new detector version needs a new `learning.DetectorVersion`, which starts its own checkpoint and candidate namespace.
4. New signal sources that are not experience events need their own loader that feeds `learning.Run`. Keep correction text and any free text out of `Signal`. Feedback classification is the worked example: `discovery.FeedbackSource` (implemented by `feedback.Discovery`) supplies typed `learning.FeedbackFact` values, `learning.FeedbackRun` wraps one in a pseudo-run, `learning.FeedbackDetector` emits `human-correction` signals, and the stream keeps its own checkpoint (`detector_checkpoints`, detector `feedback`) inside the same scan transaction rules.
5. A kind that needs its own durable records or its own eligibility rule (procedure mining is the worked example) implements `discovery.Hook` and sets `discovery.Service.Hooks[kind]`. `Observe` is pure. `Persist` and `Gate` run inside the scan transaction, so observations, candidates and the checkpoint commit together. `Persist` may name signatures to re-evaluate, so evidence with no signal of its own (a counterexample) can still take eligibility back before a candidate is linked. `Settings.KindWindows`, `KindPerDay` and `ActorsOptional` give a kind its own window, daily quota and actor rule, and `Service.Reports[kind]` builds its gap. `procedure.Enable` shows the wiring. The procedure kind is described in [Procedure mining](procedure-mining.md).

Knowledge lifecycle adds the `knowledge-conflict` kind: one candidate and one gap per distinct unresolved claim conflict, scanned with the experience scan. See [Knowledge lifecycle](knowledge-lifecycle.md).
