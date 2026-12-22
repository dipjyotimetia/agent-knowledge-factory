# SLOs and alerts

Proposed service level objectives for one workspace (one release), the
signals behind them, and what to do when an alert fires. The rules are in
`deployments/monitoring/prometheus-rules.yaml`; the Helm chart installs them
as a PrometheusRule with `metrics.prometheusRule.enabled`.

These are starting targets. Measure a month of traffic with the recording
rules before you promise them to anyone, and tighten or loosen them then.

## Prerequisites

- `AKF_METRICS_ADDR` and `AKF_METRICS_TOKEN` on factoryd and the worker (chart:
  `metrics.enabled` and `metrics.tokenSecret`), scraped every 30s.
- kube-state-metrics for `AKFWorkerUnavailable`.
- Counters are process-local and reset on restart; `rate()` and `increase()`
  handle that. They carry fixed labels only: no workspace, user, query or
  identifier. The scrape target (namespace, job, pod) names the workspace.

## Objectives

| SLO | Target (30 days) | Indicator | Error budget |
|---|---|---|---|
| Availability | 99.5% of `/v1` requests do not return 5xx | `akf_http_requests_total` by `code_class`, health routes excluded | 0.5% (about 3.6 hours of full outage) |
| Retrieval latency | 99% of `GET /v1/search` and `POST /v1/context` complete in 1s | `akf_http_request_seconds` bucket `le="1"` | 1% |
| Publication freshness | 99% of merged changes are published, or rejected with a receipt, within 15 minutes | `akf_publication_queue_oldest_seconds` (worker) | time above 900s |
| Worker readiness | The worker is ready 99.5% of the time | `akf_process_ready`, `kube_deployment_status_replicas_available` | 0.5% |

Not objectives: model and embedding provider latency (outside our control;
watched by `akf_embedding_*`), curation throughput (paced by schedules and
human review), and MCP stdio (no server-side metrics).

The availability and latency SLOs use multi-window, multi-burn-rate alerts: a
fast burn (14.4x the budget over 1h and 5m) pages; a slow burn (6x over 6h and
30m) opens a ticket.

## Alerts and responses

### Availability

`AKFAvailabilityBudgetFastBurn` (critical), `AKFAvailabilityBudgetSlowBurn`,
`AKFHighErrorRate` (warning).

1. `sum by (route) (rate(akf_http_requests_total{code_class="5xx"}[5m]))` finds
   the route.
2. `/readyz` on factoryd: 503 means Postgres is unreachable. Check the
   database and `AKFDBPool*`.
3. `POST /v1/context` or search returning 503 `vector_unavailable` with
   `SEARCH_VECTOR_STRICT=1`: the embedding provider is down (`AKFEmbeddingErrors`).
4. Responses with `{"code":"timeout"}`: handler deadline `AKF_HTTP_REQUEST_TIMEOUT`;
   see retrieval latency below.

### Retrieval latency

`AKFRetrievalLatencyBudgetFastBurn`, `AKFRetrievalLatencyBudgetSlowBurn`.

1. `akf:retrieval_seconds:p95_5m` splits by ranking `mode` and `op`. A jump
   only in `vector` or `hybrid-rrf` points at the embedding provider
   (`akf_embedding_request_seconds`).
2. Pool waits (`akf_db_pool_waited_acquires_total`) mean the pool is too small
   for the request rate; raise `AKF_DB_MAX_CONNS` within the budget in the
   operations guide, or add factoryd replicas.
3. Statements cut at 15s show as 5xx; check slow queries on the server.

### Publication

- `AKFPublicationQueueStuck` (15 minutes), `AKFPublicationLagCritical` (1
  hour): `kfactory publication status` shows the operation and its last
  reason. Common causes: the worker is not ready, GitHub is unreachable, the
  evaluation gate keeps failing (`retry` results) until `retry-exhausted`. Held
  operations are excluded from the age; they wait for an operator.
- `AKFPublicationRejections`: read the receipts; a rejected operation is a
  gate doing its job, but several in an hour usually mean a broken tree on the
  default branch.
- `AKFPublicationWithheld`: a merged change is not being served, because it has
  no valid evidence; everything else is. `kfactory publication status` names
  the file and the reason. See
  [withheld changes](publication.md#a-change-is-left-out-of-a-release-withheld).
- `AKFPublicationHeld` (info, after a day): an operator must resume or roll
  back (see [rollback](rollback.md)). Publication control is CLI only.
- `AKFBranchRulesetUnprotected` (critical): the knowledge repository ruleset
  no longer blocks the App. Fix the ruleset; see [GitHub App](github-app.md).
  A worker that starts in this state stays not ready until it is fixed.

### Worker readiness

`AKFWorkerNotReady` (15 minutes at `akf_process_ready == 0`) and
`AKFWorkerUnavailable` (no available replica).

The worker does not exit when Postgres, GitHub or Temporal is unreachable at
startup. It retries with backoff and logs `dependency not ready; retrying`
with `dependency=database|forge|temporal`; `akf_startup_retries_total` counts
attempts by dependency. Fix the dependency; the worker becomes ready on its
next attempt (at most a minute later). A worker that exits at start has an
invalid configuration: read the last log line.

### Database

- `AKFDBPoolSaturated`: more than 90% of a pod's pool is in use for 10
  minutes.
- `AKFDBPoolWaiting`: more than one acquisition per second waits.
- `AKFDBPoolAcquireCanceled`: requests gave up waiting for a connection;
  users saw errors.

Size the pool with the formula in the
[operations guide](../operations-guide.md#connection-sizing-and-pgbouncer)
before raising it: every replica multiplies it.

### Sources

The worker samples three gauges after every source sync, over the configured,
shareable, unretired sources of its workspace. A failed sync or permission
check still finishes the workflow successfully, so these alerts are the
signal.

- `AKFSourceSyncFailing`: some source's consecutive failure count
  (`akf_source_max_consecutive_failures`, sync and permission check) is 3 or
  more. Run `kfactory sources status` and read `last_error_code`:
  `unauthorized` or `credential-unavailable` is a rotated or expired token,
  `provider-denied` is a removed grant, `rate-limited` and
  `budget-exhausted` usually recover by themselves.
  `akf_source_sync_runs_total{provider,outcome,code}` shows the trend.
- `AKFSourceAccessExpiringSoon`: the earliest time at which an allowed source
  stops being served (`akf_source_access_expires_timestamp_seconds`, the
  earlier of the last permission check's expiry and the operator attestation
  `shareable_until`) is less than 6 hours away. With the default 24-hour
  `permission_ttl` this means checks have failed for about 18 hours. Fix the
  credential, or renew the attestation. A source with `permission_ttl` of 6
  hours or less fires this alert all the time; raise the threshold for it.
- `AKFSourceDenied`: `akf_sources_denied` counts shareable sources whose
  access decision is deny. Knowledge citing them is hidden and releases that
  cite them are rejected `source-revoked`. If the denial is intended, set
  `workspace_shareable: false` or retire the source.
- `AKFSourceObjectsRejected`: more than 20 objects rejected in 6 hours
  (`akf_source_objects_rejected_total`, by provider). Read the reject codes
  in `source_changes`.

### Learning loop

- `AKFInvestigationErrors`: more than 20% of investigation steps
  (`akf_investigation_steps_total`) fail over an hour. Check the worker log
  and the model and GitHub connectivity.
- `AKFReplayUnavailable`: more than half of at least four replay comparisons
  in 6 hours (`akf_replay_comparisons_total`) could not run.

### Other

- `AKFBackgroundPanics`: a background loop (`loop`) panicked and was restarted.
  After three panics in a row the process is not ready until the loop has run
  for five minutes. The log has the stack; it is a bug to report.
- `AKFRetentionFailing`: a retention pass failed; it retries daily. Check the
  worker log for the table.
- `AKFEmbeddingErrors`: more than 20% of embedding calls fail. Lexical search
  keeps working; vector modes fall back with a label unless strict.
- Audit chain: `kfactory audit verify` does not export a metric yet. Run it on
  a schedule outside the cluster and alert on a non-zero exit.

## Metrics added for these SLOs

| Metric | Process | Labels |
|---|---|---|
| `akf_publication_queue_depth` | worker | `state`: queued, validating, staged, held |
| `akf_publication_queue_oldest_seconds` | worker | none |
| `akf_db_pool_connections` | both | `state`: acquired, idle, constructing, total, max |
| `akf_db_pool_waited_acquires_total`, `akf_db_pool_canceled_acquires_total` | both | none |
| `akf_retrieval_seconds` | factoryd | `mode`, `op` (search, context), `result` |
| `akf_embedding_requests_total`, `akf_embedding_texts_total`, `akf_embedding_request_seconds` | both | `provider` (hash, openai), `result` |
| `akf_process_ready` | worker | none |
| `akf_publication_withheld_files` | worker | none |
| `akf_background_panics_total` | both | `loop` |
| `akf_startup_retries_total` | worker | `dependency`: database, forge, temporal |
| `akf_source_sync_runs_total` | worker | `provider` (github, notion, slack, sharepoint), `outcome` (complete, partial, failed, skipped, revoked), `code` (a stable code, `none` on success) |
| `akf_source_objects_rejected_total` | worker | `provider` |
| `akf_sources_denied`, `akf_source_max_consecutive_failures`, `akf_source_access_expires_timestamp_seconds` | worker | none |
