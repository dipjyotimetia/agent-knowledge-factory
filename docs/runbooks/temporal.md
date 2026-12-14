# Temporal

How the factory uses Temporal, how to connect it, what it creates there, and
how to inspect and recover it. Connection variables are also listed in the
[operations guide](../operations-guide.md#6-temporal); local Compose setup is
in [local development](local-development.md).

## What Temporal does here, and what it does not

Temporal runs the curation loop's durable steps: investigating a gap,
draining the investigation queue, retention, source sync, learning discovery
and re-embedding. Every model call, HTTP call and SQL statement runs in an
activity; workflow code only orders them (`internal/workflows/CLAUDE.md`).

Temporal is **not** a source of truth:

- Approved knowledge lives in Git; operational state (gaps, attempts, leases,
  publication operations, audit) lives in PostgreSQL.
- An attempt is dispatched from its PostgreSQL row, keyed on the attempt id,
  so a lost workflow is dispatched again and a duplicate start is refused.
- Publication (release validation, promotion, hold, rollback) does not use
  Temporal at all: it is a PostgreSQL queue polled by the worker.

So losing Temporal's database drops in-flight workflows but no knowledge and
no decision ([backup and restore](backup-restore.md#consistency-across-git-postgresql-and-temporal)).

| Process | Needs Temporal for | Without it |
|---|---|---|
| `factory-worker` | Everything it runs | Not ready (`/readyz` 503, `akf_process_ready 0`); retries with backoff and logs `dependency not ready; retrying` with `dependency=temporal` |
| `factoryd` | Waking a workflow on a reviewer's reject | Connects lazily: search, context, intake and merge-driven releases keep working; a reject answers an error until Temporal is back. `TEMPORAL_ADDRESS` unset turns reviewer rejects off (503) |
| `kfactory curate` | `--resume` and dispatch | Fails with the dial error |

## Run Temporal

- **Temporal Cloud.** Create a namespace per environment, and an API key for
  a service account limited to that namespace.
- **Self-hosted on Kubernetes.** Use the official Temporal Helm chart
  (`temporalio/temporal`) with its own PostgreSQL (or Cassandra), not the
  factory database. Size history shards before the first start; they cannot
  change later.
- **Not for production:** `temporalio/auto-setup`, which Compose and the kind
  test use. It migrates its schema at every start and runs every service in
  one process.

Supported server: 1.29 (CI runs `temporalio/auto-setup:1.29.1`). Go SDK
v1.52.

### Namespace

One namespace can serve every workspace: task queues and IDs carry the
workspace id. A separate namespace per environment (staging, production) is
the usual split.

```bash
temporal operator namespace create --namespace akf --retention 7d
```

Retention is how long closed workflow histories stay visible. 7 days is
enough to investigate a failed attempt; the durable record is the attempt row
and the audit chain in PostgreSQL.

## Connect

| Variable | Meaning |
|---|---|
| `TEMPORAL_ADDRESS` | Frontend `host:port`. Unset: the worker idles, factoryd turns reviewer rejects off |
| `TEMPORAL_NAMESPACE` | Namespace; empty is `default` |
| `TEMPORAL_TASK_QUEUE` | Queue prefix; empty is `knowledge-curator`. The worker appends `-<workspace>` |
| `TEMPORAL_API_KEY` | Temporal Cloud API key (turns TLS on) |
| `TEMPORAL_TLS_CERT`, `TEMPORAL_TLS_KEY` | mTLS client certificate and key **file paths**, set together |
| `TEMPORAL_TLS_CA`, `TEMPORAL_TLS_SERVER_NAME` | CA bundle file and the server name to verify |

With the Helm chart, `temporal.address`, `temporal.namespace`,
`temporal.taskQueue` and `temporal.tls.*` set these on factoryd and the
worker. Mount mTLS files with `extraVolumes` and `extraVolumeMounts`, and put
`TEMPORAL_API_KEY` in `worker.extraSecret` and `factoryd.extraSecret`
(see `deployments/helm/akf/ci/full-values.yaml` for an mTLS example). With
`networkPolicy.enabled`, the default egress allows port 7233; Temporal Cloud
listens on 7233 too.

The SDK logs through the process logger, so its lines follow
`AKF_LOG_FORMAT` and `AKF_LOG_LEVEL`.

## What the worker creates

Task queue: `<TEMPORAL_TASK_QUEUE or knowledge-curator>-<workspace>`, for
example `knowledge-curator-acme`. Every workflow and activity of a workspace
runs on it.

### Schedules

The worker creates or updates these at start (idempotently; an operator's
pause and note are kept). Each skips a tick while the previous run is still
going (`SCHEDULE_OVERLAP_POLICY_SKIP`).

| Schedule ID | Workflow | Interval | When |
|---|---|---|---|
| `akf-curation-<ws>` | `DrainInvestigationsWorkflow` | `CURATION_INTERVAL` (24h) | Always |
| `akf-retention-<ws>` | `RetainWorkspaceWorkflow` | 24h | Always |
| `akf-sources-<ws>` | `SyncSourcesWorkflow` | Shortest `poll_interval` of the shareable sources (15m default) | Tracked sources configured |
| `akf-discovery-<ws>` | `DiscoverLearningWorkflow` | `learning.interval` (15m) | Learning discovery on |
| `akf-reembed-<ws>` | `ReembedWorkspaceWorkflow` | `AKF_EMBEDDINGS_INTERVAL` (1h) | An embeddings provider configured |

`AKF_PAUSE_INTAKE=1` pauses `akf-curation-<ws>` with the note
`AKF_PAUSE_INTAKE` and stops attempt dispatch; retention and re-embedding keep
running. Clearing it unpauses only a schedule carrying that note, so a pause
you set by hand, with another note, survives a worker restart.

### Workflows

| Workflow | ID | Started by |
|---|---|---|
| `InvestigateGapWorkflow` | `curate-<ws>-<gap>-<attempt>` | The worker's attempt dispatch (from the PostgreSQL queue) and `kfactory curate` |
| `DrainInvestigationsWorkflow` | `akf-curation-<ws>` (scheduled) | Schedule; pages 50 gaps and continues as new after 10 pages |
| `RetainWorkspaceWorkflow` | `akf-retention-<ws>` | Schedule |
| `SyncSourcesWorkflow` | `akf-sources-<ws>` | Schedule |
| `DiscoverLearningWorkflow` | `akf-discovery-<ws>` | Schedule |
| `ReembedWorkspaceWorkflow` | `akf-reembed-<ws>` | Schedule |

Signals on `InvestigateGapWorkflow`: `investigation-review` (a reviewer's
decision) and `resume-investigation`. Do not send them by hand: use the API
(`POST /v1/gaps/{id}/approval`) or `kfactory curate --resume <attempt-id>`,
which record the decision in PostgreSQL first.

## Inspect

With the [Temporal CLI](https://docs.temporal.io/cli) pointed at the same
address and namespace (`--address`, `--namespace`, or `TEMPORAL_*` env):

```bash
WS=acme
Q=knowledge-curator-$WS

# Is a worker polling? Expect at least one poller per replica.
temporal task-queue describe --task-queue "$Q"

# Schedules, their next run and whether they are paused.
temporal schedule list
temporal schedule describe --schedule-id "akf-curation-$WS"

# Running and recent investigations of the workspace.
temporal workflow list --query "WorkflowId STARTS_WITH 'curate-$WS-' AND ExecutionStatus='Running'"
temporal workflow list --query "WorkflowId STARTS_WITH 'curate-$WS-' AND ExecutionStatus='Failed'"

# One attempt's history (the failing activity and its error).
temporal workflow show --workflow-id "curate-$WS-<gap>-<attempt>"
```

Prefer the factory's own view for decisions: `GET /v1/gaps/{id}`,
`GET /v1/review`, `kfactory curate` and the attempt rows
([investigation recovery](investigation-recovery.md)).

## Operate

### Run a schedule now, or pause one

```bash
temporal schedule trigger --schedule-id "akf-sources-$WS"
temporal schedule toggle --schedule-id "akf-discovery-$WS" --pause --reason "source outage"
temporal schedule toggle --schedule-id "akf-discovery-$WS" --unpause --reason "resolved"
```

To stop all new investigations, set `AKF_PAUSE_INTAKE=1` on the worker
(`worker.extraEnv` in the chart) instead of pausing schedules one by one.

### A stuck or failed investigation

1. `temporal workflow show` on its ID to find the failing activity and error.
2. Fix the cause (credentials, source access, model provider, budget).
3. Resume or retry through the factory: `kfactory curate --resume <attempt-id>`
   or `kfactory curate --gap <gap-id>`. The drain also retries transient
   failures on its next run.

Terminating a workflow (`temporal workflow terminate`) is safe but blunt:
reconciliation finds an attempt whose workflow closed without recording its
end and ends it `activity-failed-transient`, which returns the gap to
`triaged`. Never reset a workflow to an earlier event: activities that opened
a pull request or wrote rows would run again.

### Deploy a new worker version

- Helm defaults to replacing the old worker before starting the new one.
  Opt in to overlapping versions only after the [upgrade checks](upgrade.md#worker-rollout-with-waiting-reviews).
  A stopping worker drains activities for `AKF_WORKER_STOP_TIMEOUT` (100s);
  the chart gives it a 150s grace period.
- Workflow code changes must stay replay-compatible with running executions:
  any changed step is guarded with `workflow.GetVersion`
  (`internal/workflows/CLAUDE.md`). Two version markers exist today:
  `review-check-refused-fails-at-once` and `sync-cancel-stops`. Do not remove a marker
  while executions that recorded it may still be open (longer than the
  namespace retention and the longest review window).
- A non-determinism error after a deploy (`[TMPRL1100]` in worker logs, a
  workflow task failing repeatedly) means a change missed its guard. Roll the
  worker back; the stuck workflows continue on the old code.

### Temporal outage

- factoryd keeps serving; reviewer rejects fail until Temporal answers.
  Merges still queue releases.
- Worker `/readyz` fails and `AKFWorkerNotReady` fires after 15 minutes.
  Publication starts on a cold worker once Postgres, branch rules and source
  registry checks pass, and continues during an outage; check
  `/readyz/publication` and the queue age independently. Temporal dial and
  schedule setup retry until recovery or shutdown. Do not restart a worker
  to clear a Temporal outage.
- Once Temporal is back, running workflows continue where they were,
  schedules resume, and queued attempts are dispatched.

### Lost Temporal data or a new namespace

Point the worker at the new namespace and restart it. It recreates every
schedule, and attempt dispatch starts queued attempts again from PostgreSQL.
Attempts that were running in the lost namespace are ended by reconciliation
and retried by the drain. Follow the order in
[backup and restore](backup-restore.md), including the isolated restore and
safety checks before accepting traffic.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Worker logs `dependency not ready; retrying` with `dependency=temporal` | Wrong `TEMPORAL_ADDRESS`, a network policy blocking 7233, TLS mismatch, or Temporal down. The image has no shell or network tools; check from a debug pod that has the Temporal CLI (the `temporalio/admin-tools` image): `temporal operator cluster health --address <addr>` |
| `Namespace <name> is not found` | Create the namespace, or fix `TEMPORAL_NAMESPACE` |
| `x509: certificate signed by unknown authority` | Set `TEMPORAL_TLS_CA` to the CA that signed the frontend certificate, and `TEMPORAL_TLS_SERVER_NAME` if you dial by IP or a different name |
| `TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together` at start | Set both or neither |
| `task-queue describe` shows no pollers | No worker is running for that workspace, it is not ready, or it uses another `TEMPORAL_TASK_QUEUE` or namespace |
| Schedules missing | The worker has not reached ready, or the feature that owns the schedule is off (see the schedule table) |
| Reviewer reject answers an error | factoryd cannot reach Temporal; check its logs. Retry once Temporal answers |
| Temporal container exits at start (Compose, kind) | `DB` must be `postgres12` or `postgres12_pgx`; do not point `DYNAMIC_CONFIG_FILE_PATH` at a file the image lacks |
