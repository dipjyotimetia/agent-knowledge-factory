# Kubernetes operations

Day-2 operation of a Helm install: checking health, scaling, rolling changes,
rotating secrets, draining nodes and diagnosing pods. The first install is in
[install on Kubernetes](install-kubernetes.md), upgrades in
[upgrade](upgrade.md), Temporal in [Temporal](temporal.md) and alerts in
[SLOs and alerts](slo.md).

Commands assume release `akf` in namespace `akf`. The Deployments are
`akf-factoryd` and `akf-worker`, the Service `akf-factoryd`, the migration Job
`akf-migrate`. Pods carry `app.kubernetes.io/instance=akf` and
`app.kubernetes.io/component=factoryd|worker|migrate`.

## What runs

| Workload | Kind | State | Probes | Scales |
|---|---|---|---|---|
| factoryd | Deployment, `maxUnavailable: 0` | None (stateless) | `/healthz` (startup, liveness), `/readyz` (readiness, pings PostgreSQL), port `http` 8080 | `replicaCount` or the HPA |
| factory-worker | Deployment | None; work is claimed from PostgreSQL and Temporal | `/healthz`, `/readyz` on port `health` 8081 (ready after PostgreSQL, the GitHub ruleset check and Temporal) | `worker.replicaCount`; several replicas are safe |
| migrate | Job, Helm pre-install and pre-upgrade hook | None | — | Once per install or upgrade |

The images are distroless and run as UID 65532 with a read-only root
filesystem: there is no shell. `kubectl exec` can run the binaries
(`/kfactory`, `/factoryd -healthcheck`) but not `sh` or `curl`. Use
`kubectl debug` or a separate pod for network checks.

## Check health

```bash
kubectl -n akf get deploy,pods,job,pdb,hpa -l app.kubernetes.io/instance=akf
kubectl -n akf rollout status deploy/akf-factoryd
kubectl -n akf rollout status deploy/akf-worker

# Readiness detail, through the Service.
kubectl -n akf port-forward svc/akf-factoryd 8080:8080 &
curl -s localhost:8080/readyz     # {"status":"ready","publication":...,"mcp":...}

# State of the knowledge pointer and the publication queue.
kubectl -n akf exec deploy/akf-worker -- /kfactory publication status
kubectl -n akf exec deploy/akf-worker -- /kfactory version
```

Logs are JSON by default (`logFormat: json`), one object per line on stderr:

```bash
kubectl -n akf logs deploy/akf-worker --since=15m | jq -r 'select(.level!="DEBUG") | "\(.time) \(.level) \(.msg)"'
kubectl -n akf logs deploy/akf-factoryd --since=15m | jq 'select(.status>=500)'
```

## Scale

- **factoryd.** Stateless; scale freely with `replicaCount`, or set
  `factoryd.autoscaling.enabled` (CPU target 70%, 2 to 6 replicas by
  default). Run at least 2 replicas in production and turn on
  `factoryd.pdb.enabled` so a drain keeps one serving. The per-actor rate
  limit is held per replica, so N replicas allow N times the configured rate.
- **Worker.** One replica is enough for most workspaces; more add throughput
  for activities and failover. Publication, dispatch, schedules and source
  registration are safe with several replicas
  ([worker startup and replicas](../operations-guide.md#worker-startup-and-replicas)).
- **Database connections.** Every replica of either opens up to
  `database.maxConns` (default 8). Check the budget before scaling, and use
  the HPA's `maxReplicas`, not the current count
  ([connection sizing](../operations-guide.md#connection-sizing-and-pgbouncer)).

```bash
helm upgrade akf deployments/helm/akf -n akf -f values.yaml --set replicaCount=3
```

Prefer changing values and running `helm upgrade` over `kubectl scale`: Helm
resets a manual scale on the next upgrade.

## Roll out a change

| Change | Rolls pods by itself? | Do |
|---|---|---|
| Chart values, `config.extra` | Yes: the config checksum annotation changes | `helm upgrade` |
| `config.existingConfigMap` contents | No (no checksum) | `kubectl -n akf rollout restart deploy/akf-factoryd deploy/akf-worker` |
| A Secret (database URL, tokens, GitHub App key) | No | Update the Secret, then `rollout restart` both Deployments |
| Image tag or digest | Yes | `helm upgrade` ([upgrade](upgrade.md)) |

A rollout of factoryd drops no request: a new pod takes traffic only once
ready, and a stopping pod sleeps `factoryd.preStopSleepSeconds` (5s) so load
balancers stop sending to it, then drains in-flight requests. The kind
end-to-end test checks this on every pull request.

A stopping worker lets in-flight activities run for `AKF_WORKER_STOP_TIMEOUT`
(100s), then stops its background loops and flushes telemetry. The grace
period (`worker.terminationGracePeriodSeconds`, 150s) covers all of it. If you
lower the grace period, lower `AKF_WORKER_STOP_TIMEOUT` with
`worker.extraEnv` so the sum stays at least 10s below it.

## Rotate secrets

- **Database password.** Create the new password on the role, update the
  `akf-database` Secret, `rollout restart` both Deployments, then drop the old
  password. The installer Secret is read only by the migration Job.
- **Agent and reviewer bearer tokens.** Add a second `tokens[]` entry with a
  new `token_env` (and `expires_at` on the old one), put the new value in
  `factoryd.extraSecret`, roll out, move clients, then remove the old entry
  and value. Tokens are compared at request time against the process
  environment, so a Secret change needs a restart.
- **GitHub App private key.** Add the new key in GitHub, update
  `worker.extraSecret` (`GITHUB_APP_PRIVATE_KEY`), restart the worker, then
  delete the old key in GitHub.
- **Webhook secret.** GitHub sends one secret; change it in GitHub and
  `GITHUB_WEBHOOK_SECRET` together, then restart factoryd. Deliveries in the
  gap fail with 401; reconciliation picks up a missed push
  ([reconciliation and missed webhooks](../operations-guide.md#reconciliation-and-missed-webhooks)).

## Pause intake

Stop new investigations without stopping publication, for an incident or a
restore:

```yaml
worker:
  extraEnv:
    - {name: AKF_PAUSE_INTAKE, value: "1"}
```

`helm upgrade`, and remove the entry to resume. factoryd also honours
`AKF_PAUSE_INTAKE` (it stops starting investigations for new gaps); add it to
`factoryd.extraEnv` as well for a full stop. Publication hold and rollback are
operator actions on a workstation, not chart settings
([rollback and recovery](rollback.md)).

## Nodes, drains and disruption

- With `factoryd.pdb.enabled` and 2 or more replicas, a drain waits until
  another factoryd pod is ready. Do not enable the PDB with one replica: it
  blocks the drain.
- `worker.pdb` is off by default. A drained worker finishes in-flight
  activities within its grace period; Temporal retries what was cut short and
  the publication lease expires and is reclaimed.
- `topologySpread` spreads replicas over nodes and zones with
  `ScheduleAnyway`. Use `DoNotSchedule` for a hard rule once the cluster has
  the capacity.

## Storage and memory

- `/tmp` is an `emptyDir` with a `sizeLimit` (factoryd 256Mi, worker 2Gi).
  The worker writes candidate and skill-vetting trees there; a pod that
  exceeds the limit is evicted (`kubectl describe pod` shows
  `ephemeral local storage usage exceeds`). Raise `worker.tmp.sizeLimit` with
  the knowledge repository's size.
- The worker's memory limit (2Gi) follows about 3 × `AKF_FORGE_MAX_TREE_BYTES`
  (512 MiB) plus the index build. `OOMKilled` during a release means a larger
  repository: raise `worker.resources.limits.memory`, or lower
  `AKF_FORGE_MAX_TREE_BYTES` with `worker.extraEnv` for a small one
  ([large knowledge repositories](publication.md#large-knowledge-repositories)).
- `medium: Memory` puts `/tmp` in RAM, where it counts against the memory
  limit.

## Network policies

`networkPolicy.enabled` denies all ingress and egress except DNS, PostgreSQL
(5432), Temporal (7233), HTTPS to public addresses (GitHub, sources, model
APIs; link-local metadata excluded), API ingress from `apiFrom` and scrapes
from `metricsFrom`. Narrow the PostgreSQL and Temporal rules with a `to:`
selector, and add OTLP (4317/4318) if you export telemetry. The CNI must
enforce NetworkPolicy. On first install the migration Job runs before the
policies exist.

## Observe

- `metrics.enabled` (with `metrics.tokenSecret`) serves Prometheus metrics on
  port 9090 of both workloads; `metrics.serviceMonitor.enabled` and
  `metrics.prometheusRule.enabled` install the ServiceMonitor and the alert
  rules. Responses are in [SLOs and alerts](slo.md).
- `otlpEndpoint` exports traces and metrics over OTLP/HTTP.
- `AKFWorkerUnavailable` needs kube-state-metrics.

## Diagnose a pod

| Symptom | Likely cause | Check and fix |
|---|---|---|
| `helm install` or `upgrade` fails on the hook | The migration Job failed or hit `migrate.activeDeadlineSeconds` (600s) | `kubectl -n akf logs job/akf-migrate`. A stuck migration lock means another installer session holds `pg_advisory_lock`: find it in `pg_stat_activity` |
| `CreateContainerConfigError` | A Secret or key named in values does not exist | `kubectl -n akf describe pod`; create the Secret (`env.databaseUrlSecret`, `*.extraSecret`) |
| `ImagePullBackOff` from GHCR | The package is private | Make it public, or set `imagePullSecrets` ([install](install-kubernetes.md#4-install)) |
| `CrashLoopBackOff`, last log line `config: ...` | Invalid configuration: an unknown YAML key, a malformed duration, an unset `token_env` outside `AKF_DEV`, `AKF_REQUIRE_BRANCH_RULESET=0` without `AKF_DEV` | `kubectl -n akf logs <pod> --previous`; fix the value |
| Worker `Running` but not ready | A dependency is unreachable; the worker retries instead of exiting | Logs show `dependency not ready; retrying` with `dependency=database|forge|temporal` ([Temporal](temporal.md#troubleshooting), [GitHub App](github-app.md)) |
| factoryd not ready | PostgreSQL unreachable or the wrong database | `/readyz` body; `AKF_DATABASE_URL` points at the `akf_app` role |
| `/v1/search` answers 503 `retrieval_unavailable` | Nothing published yet, or quarantined with no fallback | `kfactory publication status` ([publication](publication.md)) |
| Pod `Evicted` | `/tmp` over its `sizeLimit`, or node pressure | Raise `*.tmp.sizeLimit`; set ephemeral-storage requests on busy nodes |
| `OOMKilled` worker | Release of a large repository | See storage and memory above |
| Pods `Pending` | Resources, or a `DoNotSchedule` spread that cannot be met | `kubectl -n akf describe pod` events |
| Requests fail during rollout | `preStopSleepSeconds` 0, or a Kubernetes older than 1.30 (the sleep action is left out) | Upgrade the cluster, or keep `replicaCount` ≥ 2 and the PDB on |

## Test a change before it reaches a cluster

`deployments/kind/e2e.sh` installs the chart on a local kind cluster and runs
the checks CI runs: install, API through the Service, upgrade, rolling restart
without failed requests, SIGTERM shutdown and the serverless container
contract. Run it after changing values or templates (`KEEP_CLUSTER=1` keeps
the cluster), and render with `make helm-check`.
