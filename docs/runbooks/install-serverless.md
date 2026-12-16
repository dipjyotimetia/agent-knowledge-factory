# Run on a serverless container platform

factoryd, the HTTP API and remote MCP, runs on serverless container platforms
such as Google Cloud Run, Knative, Amazon ECS on Fargate and
Azure Container Apps. The worker is a long-lived Temporal poller and does not
fit request-driven scaling; run it where it stays up. Kubernetes with the Helm
chart remains the reference install ([install on Kubernetes](install-kubernetes.md)).
CI checks the container contract below on every pull request
(`deployments/kind/serverless.yaml`, run by `deployments/kind/e2e.sh`).

## What runs where

| Process | Serverless? | Notes |
|---|---|---|
| `factoryd` | Yes | Stateless. Scales on requests, including to zero if cold starts are acceptable. |
| `kfactory init` | As a one-off job | Cloud Run Job, ECS run-task, Container Apps job. Run it before each new image version, as the chart's migration job does. |
| `factory-worker` | Only always-on | It polls Temporal and runs background loops, so it needs CPU between requests and at least one instance. Suitable: an ECS/Fargate service, Container Apps with `minReplicas: 1`, Cloud Run with CPU always allocated, `min-instances: 1` and no request-based scale-down. Not suitable: App Runner, scale to zero. |
| PostgreSQL 17 to 19 with pgvector, Temporal | External dependencies | Qualify PostgreSQL/pgvector on the actual service and region; see below. Use Temporal Cloud or your own cluster. |

## Deployment profiles

Name the deployment with `AKF_PROFILE` (file: `profile`). Without it every
process behaves as before, which is what Compose and the Helm chart use. A
profile also turns on the [database preflight](#database-preflight) unless
`AKF_DB_PREFLIGHT` is set explicitly.

| | `retrieval` | `factory` |
|---|---|---|
| Serves | search, context, get and every read route, over HTTP and MCP | everything |
| Worker | none: `factory-worker` refuses to start | exactly one live worker; it refuses to start without `TEMPORAL_ADDRESS` instead of idling |
| Temporal, GitHub App | refused: factoryd stops if `TEMPORAL_ADDRESS`, `GITHUB_APP_ID`, `GITHUB_APP_TOKEN`, `GITHUB_APP_INSTALLATION_ID` or the App private key is set | `TEMPORAL_ADDRESS` required |
| Writes that need a worker | refused with `503 profile_disabled` (not retryable): `POST /v1/gaps`, `POST /v1/feedback`, reviewer approval, feedback classification and dismissal, both webhooks, and the MCP tools `knowledge.report_gap` and `knowledge.submit_feedback`. `POST /v1/experience/events` answers `503 experience_disabled` and the experience MCP tools are not offered | accepted; intake persists in PostgreSQL while Temporal or the worker is away and is drained when they return |
| `/readyz` | 503 until the workspace has a release that reads would serve (same predicate as search: published, not quarantined, not marked unavailable). Body adds `profile`, `release: active`, `intake: disabled` | ready on the database alone. Body adds `profile`, `intake: enabled`, `review: disabled` when no Temporal client is wired, and `processing`: `idle` or `queued` with queued investigations, pending publication operations and pending source syncs and the age of the oldest of each (counts stop at `count_cap`), or `unknown` when the backlog cannot be read |

A retrieval-only deployment serves the releases a full factory published to
the same database. It needs no Temporal namespace, no GitHub App and no worker,
and an agent that reports a gap there gets a clear, final refusal rather than a
202 for work that never runs. Alert on `processing.oldest_*_seconds` in the
factory profile: readiness stays green while the worker is down, by design,
so the backlog age is the signal that it is not draining. `/readyz` is
unauthenticated; it carries counts and ages, never content.

## The container contract

The image is `ghcr.io/dipjyotimetia/agent-knowledge-factory` (distroless, runs
as UID 65532, no shell). Its entrypoint is `/factoryd`; the worker and the CLI
are `/factory-worker` and `/kfactory` in the same image.

- **Port.** factoryd listens on `PORT` when the platform sets it and
  `AKF_HTTP_ADDR` is unset. Otherwise `:8080`.
- **Config without a file.** Put the YAML config in `AKF_CONFIG_YAML` when the
  platform cannot mount a file. It is parsed as strictly as the file (an
  unknown key stops the process). Do not set `AKF_CONFIG` as well.
- **Secrets.** Inject them as environment variables from the platform's secret
  manager: `AKF_DATABASE_URL`, the bearer tokens named by `token_env`,
  `GITHUB_WEBHOOK_SECRET`, `TEMPORAL_API_KEY`. The config names variables
  (`token_env`, `env:` references), never values.
- **No migration at start.** Set `AKF_MIGRATE_ON_START=0` and run
  `/kfactory init` as a job with `AKF_INSTALLER_DATABASE_URL`. Otherwise every
  cold start would open an installer connection, take the migration lock and
  hold the schema-owner credential in an internet-facing service.
- **Database preflight.** Set `AKF_DB_PREFLIGHT=1` on every process and on
  the init job. The init job then checks the server before it migrates and the
  schema after; factoryd and the worker check the runtime role and row-level
  security before they serve, and exit with an actionable message (no
  connection string) on a wrong major version, an old or missing extension, a
  text-search configuration the server lacks, a privileged or operator role,
  or a workspace table without forced row-level security. See
  [Database preflight](#database-preflight).
- **Health.** `/healthz` answers while the process runs (liveness, startup);
  `/readyz` also pings PostgreSQL (readiness). Where the platform runs a
  command instead (ECS container health checks), use
  `["/factoryd", "-healthcheck"]`: it reads the same config and environment as
  the server and exits 0 when the local `/healthz` answers 200.
- **Writable paths.** The root filesystem can be read-only. factoryd writes
  only to `TMPDIR` (`/tmp`). On Cloud Run `/tmp` is memory and counts against
  the memory limit.
- **Logs.** `AKF_LOG_FORMAT=json` writes one JSON object per line to stderr,
  which every platform collects.
- **Shutdown.** For a host with a 10s SIGTERM grace period, set
  `AKF_HTTP_SHUTDOWN_BUDGET=8s` (YAML: `http.shutdown_budget`). This caps the
  combined HTTP/MCP drain at 6s, with up to 1s each for background joins and
  telemetry flush. Requests exceeding the drain are canceled and connections
  closed. Normal request deadlines are separate; use 5s HTTP and remote MCP
  timeouts for the Cloud Run example so ordinary requests can finish during
  most drains. Without the budget, the previous timeout-based drain is used.
  The worker drains for `AKF_WORKER_STOP_TIMEOUT` (100s) plus up to 20s;
  lower it to fit the platform's stop timeout (ECS `stopTimeout` is at most
  120s).
- **Temporal.** factoryd connects on first use and needs Temporal only for
  reviewer actions. Leave `TEMPORAL_ADDRESS` unset to run without them.

## Database connections

Every instance opens its own pool, so the instance count multiplies
connections. Keep `AKF_DB_MAX_CONNS` at 2 to 4, cap the platform's maximum
instances, and let idle instances give connections back with
`pool_max_conn_idle_time` in the URL:

```
AKF_DATABASE_URL=postgres://akf_app:<secret>@db:5432/akf?sslmode=require&pool_max_conn_idle_time=30s
```

Above a few dozen instances put PgBouncer (transaction mode, 1.21 or later
with `max_prepared_statements`) in front, as in
[connection sizing](../operations-guide.md#connection-sizing-and-pgbouncer).

## Database preflight

The supported baseline is PostgreSQL 17, 18 or 19 with pgvector 0.8.7 or later
and `pg_trgm` ([ADR 0027](../adr/0027-simpler-runtime-for-v0.1.md)). A managed
service that offers none of those majors with that pgvector is not a
supported target until the preflight and the acceptance suite pass on it; the
preflight does not relax the baseline to fit one.

Check a database before pointing a deployment at it, read-only, with the same
image:

```bash
/kfactory preflight   # with AKF_INSTALLER_DATABASE_URL, AKF_DATABASE_URL or both
```

| Check | Connection | Fails when |
|---|---|---|
| `postgres version` | both | `server_version_num` is not major 19 |
| `extension vector` | both | installed older than 0.8.7; on the runtime connection, or on the installer after migrating, not installed; before migrating, the server offers no 0.8.7 or later |
| `extension pg_trgm` | both | as for `vector`, without a minimum version |
| `text search config` | both | `SEARCH_TEXT_SEARCH_CONFIG` (default `english`) is not a `pg_catalog` configuration of the server. There is no fallback to another language |
| `schema` | installer | a migration this image ships is missing or was changed after it was applied. Later migrations from a newer image are accepted, so an older image can run during a rollout |
| `runtime role` | runtime | the role is a superuser, bypasses row-level security, or is a member of `akf_operator` |
| `row-level security` | runtime | one of the publication, audit, control or index tables, or any `public` table with a `workspace_id` column, is missing, does not enable and force row-level security, or has no policy |
| `runtime privileges` | runtime | the role cannot read `workspaces` and the search index, can update or delete `audit_events`, or can insert into `release_quarantines` |

The whole preflight runs in one read-only transaction bounded by 15 seconds
(5 seconds a statement), so it is safe through a transaction pooler.
Migrations are not: give the init job a direct or session-pinned connection.
If the provider does not let the installer create `vector` or `pg_trgm`, an
administrator creates them first ([PostgreSQL](install-kubernetes.md#1-postgresql));
the preflight then reports them installed and the installer needs no extra
privilege. Keep the installer and operator URLs out of the serving
processes' environment.

## Limits to know

- **Rate limits are per instance.** The per-actor quota in `internal/ratelimit`
  is held in process memory, so N instances allow N times the configured rate.
  Size the quota per instance, or enforce a global limit at the load balancer.
- **Metrics scraping needs a second port.** `AKF_METRICS_ADDR` is a separate
  listener that single-port ingress cannot reach. Export over OTLP instead
  (`OTEL_EXPORTER_OTLP_ENDPOINT`). The periodic exporter runs every 15s, which
  needs CPU outside requests (Cloud Run: CPU always allocated) or it flushes
  late.
- **Webhooks.** GitHub webhook deliveries are not retried automatically; with
  scale to zero, the first delivery after idle pays the cold start. Keep one
  minimum instance if webhook latency matters.

## Example: Cloud Run

Put the non-secret settings, including the inline config, in an env file:

```yaml
# env.yaml (no secrets)
AKF_WORKSPACE_ID: acme
AKF_MIGRATE_ON_START: "0"
AKF_PROFILE: retrieval   # or factory, with TEMPORAL_ADDRESS and a worker
AKF_DB_PREFLIGHT: "1"    # the default under a profile; shown for clarity
AKF_LOG_FORMAT: json
AKF_DB_MAX_CONNS: "3"
AKF_HTTP_REQUEST_TIMEOUT: 5s
AKF_HTTP_SHUTDOWN_BUDGET: 8s
AKF_CONFIG_YAML: |
  workspace:
    workspace_id: acme
  tokens:
    - token_env: AKF_AGENT_TOKEN
      workspace_id: acme
      role: agent
      actor_id: agent-1
```

```bash
# Migrations, once per image version.
gcloud run jobs deploy akf-init --image "$IMAGE" --command /kfactory --args init \
  --env-vars-file env.yaml \
  --set-secrets AKF_INSTALLER_DATABASE_URL=akf-installer-url:latest
gcloud run jobs execute akf-init --wait

# The API.
gcloud run deploy akf --image "$IMAGE" --port 8080 --max-instances 20 \
  --env-vars-file env.yaml \
  --set-secrets AKF_DATABASE_URL=akf-app-url:latest,AKF_AGENT_TOKEN=akf-agent-token:latest
```

`--port` sets `PORT`; Cloud Run's HTTP probes can target `/healthz` and
`/readyz` directly.


## Provider qualification

Keep PostgreSQL 17 to 19, pgvector >= 0.8.7 and pg_trgm. This is a compute deployment
map, not a claim that each provider's managed database meets that baseline.

| Target | API | Worker, when enabled | Installer |
| --- | --- | --- | --- |
| Google Cloud | Cloud Run service | Cloud Run worker pool or always-on container | Cloud Run Job |
| AWS | ECS/Fargate service (or ECS Express Mode) | Private ECS/Fargate service | One-off Fargate task |
| Azure | Container Apps with HTTPS ingress | Private Container App, min replicas 1 | Manual Container Apps Job |

Use a private approved database, separate secret-manager credentials for
installer, runtime and operator, and verify the database's CA (for libpq TLS
use `sslmode=verify-full` with the correct trust bundle). Qualify one provider
at a time against a disposable workspace and pin the same image digest for
all three commands. Record the following in [#112](https://github.com/dipjyotimetia/agent-knowledge-factory/issues/112)
or the deployment's evidence record. Mark unrun cases **not tested**:

1. Provider/region, image digest, engine and extension versions, network/TLS
   and pooler mode, effective workload/DB roles. Run installer job twice,
   verify runtime preflight, and prove the runtime role cannot migrate, use
   operator controls or read a second workspace. Test real transaction pooling
   when configured. Distinguish supplied DB from provider-managed DB.
2. With a published synthetic release, record cold and warm HTTPS times.
   From the actual client network, perform OAuth discovery, initialize remote
   MCP and call a read tool. Verify issuer/audience rejection and token
   rotation across replicas. Repeat with no Temporal and verify writes refuse
   in the retrieval profile. A 200 from `/readyz` is not MCP evidence.
3. While an MCP call is in flight, replace a revision on the provider.
   Record whether the call finished or was intentionally cut at the drain,
   request retries, and time from SIGTERM to container exit. Exercise max
   replicas and verify the connection budget from actual DB metrics.
4. In factory mode, cold-start a worker with Temporal unreachable, deliver a
   signed synthetic merge twice, and verify one release becomes active.
   Worker `/readyz/publication` should pass while `/readyz` fails. Restore
   Temporal and verify one unfinished review resumes. Use liveness for
   restarts; do not restart a healthy publishing worker based on the full
   readiness probe alone.
5. Run the [isolated restore drill](backup-restore.md#restore-procedure-also-the-quarterly-drill)
   before qualifying a production workspace. A preview or unsupported hosted
   database is not production-qualified even if ingress checks pass.
