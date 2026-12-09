# Run on a serverless container platform

factoryd, the HTTP API and remote MCP, runs on serverless container platforms
such as Google Cloud Run, Knative, AWS App Runner, Amazon ECS on Fargate and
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
| PostgreSQL 19 with pgvector, Temporal | Managed services | Cloud SQL / RDS / Azure Database for PostgreSQL; Temporal Cloud or your own cluster. |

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
- **Shutdown.** On SIGTERM factoryd stops accepting connections and drains for
  up to the longer of `AKF_HTTP_REQUEST_TIMEOUT` and the MCP request timeout,
  plus 5s. Cloud Run allows 10s after SIGTERM: set
  `AKF_HTTP_REQUEST_TIMEOUT=5s` there, or accept that a long request can be
  cut. The worker drains for `AKF_WORKER_STOP_TIMEOUT` (100s) plus up to 20s;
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
AKF_LOG_FORMAT: json
AKF_DB_MAX_CONNS: "3"
AKF_HTTP_REQUEST_TIMEOUT: 5s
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
