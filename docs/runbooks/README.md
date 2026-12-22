# Operator runbook

Entry point for running Agent Knowledge Factory in production or locally.
This page links existing guides and fills gaps; it does not replace them.
When a step has a dedicated runbook, follow that runbook.

| Need | Go here |
|---|---|
| How the system works | [Architecture](../architecture.md), [codebase map](../codebase-map.md) |
| Env vars, CLI, HTTP, CI jobs | [Operations guide](../operations-guide.md) |
| Trust boundaries and gates | [Security](../security.md) |
| Design decisions (do not reopen lightly) | [ADRs](../adr/README.md) |
| Tag a release | [Release checklist](../release-checklist.md) |
| Documentation index | [docs/README.md](../README.md) |

**Hard rules that stay in force** (see ADRs and `AGENTS.md`):

- One process (and one Helm release) per workspace ([ADR 0011](../adr/0011-production-embeddings-and-process-binding.md), [one-workspace](one-workspace.md)).
- PostgreSQL **19** with pgvector (≥ 0.8.7) and `pg_trgm` ([ADR 0022](../adr/0022-postgresql-19-and-ann-recall.md)).
- Telemetry is **OTLP** when `OTEL_EXPORTER_OTLP_ENDPOINT` is set; LangSmith / Langfuse are not integrated ([ADR 0011](../adr/0011-production-embeddings-and-process-binding.md)).
- Skills need a human merge; non-skill auto-merge is opt-in and off by default ([ADR 0009](../adr/0009-non-skill-auto-merge.md)).
- Publication control (hold, rollback, resume, quarantine) is **CLI-only** (`kfactory`, `akf_operator` role). Not on HTTP, MCP, workflows or the worker.
- Git is the source of truth for approved knowledge; PostgreSQL is operational state and a rebuildable index. An open PR is not published knowledge.

---

## 1. System overview

### Components

| Process | Binary | Role |
|---|---|---|
| Control plane | `factoryd` | HTTP `/v1` API; optional stdio MCP (`-mcp`); optional Streamable HTTP MCP (`/mcp`) |
| Worker | `factory-worker` | Temporal worker + publication / attempt dispatch loops |
| Operator CLI | `kfactory` | Init, preflight, index, curate, audit, publication control, erasure, … |

Supporting stores: **PostgreSQL 17 to 19** (RLS via `akf.workspace_id`), **Temporal** (durable workflows; not a source of truth), **GitHub knowledge repo** (approved tree), optional model / embedding providers.

Detail: [architecture](../architecture.md). Package map: [codebase map](../codebase-map.md).

### Data flow (happy path)

1. Agent searches / reports a gap via HTTP or MCP → `factoryd` writes under RLS.
2. Worker dispatches `InvestigateGapWorkflow` → curator grounds a patch or abstains → PR opened (never merged by the factory for skills).
3. Human merges in GitHub → signed webhook / reconcile enqueues publication.
4. Worker stages, runs the release gate, promotes → agents see the new active release.

Publication itself is a **PostgreSQL queue**, not a Temporal workflow ([temporal](temporal.md)).

### Workflows (Temporal)

Task queue: `<TEMPORAL_TASK_QUEUE or knowledge-curator>-<workspace_id>`.

| Workflow | Typical ID |
|---|---|
| `InvestigateGapWorkflow` | `curate-<ws>-<gap>-<attempt>` |

The batch jobs (curation drain, retention, source sync, learning discovery,
re-embedding) are not Temporal workflows: the worker runs them from the
`scheduled_jobs` table under a lease. `kfactory jobs list` lists them.

Model and HTTP I/O run only in activities or in the lease-fenced job loop. See [temporal](temporal.md) and [investigation recovery](investigation-recovery.md).

### Workspace isolation

- `AKF_WORKSPACE_ID` / `workspace.workspace_id` binds the process; other workspaces are refused.
- Runtime role `akf_app`: `NOSUPERUSER NOBYPASSRLS`; RLS forced on workspace tables.
- Operator role `akf_operator` (member of `akf_app`) for publication control and erasure only.
- Installer DSN (`AKF_INSTALLER_DATABASE_URL`) migrates and grants; never use it as the serving DSN.

---

## 2. Prerequisites and local setup

| Tool | Used for |
|---|---|
| Go 1.27.5 (module language 1.26.0) | build, test, site |
| Make | all `make …` targets |
| Docker Compose v2 | `make demo`, `make demo-postgres`, `make dev-up` |
| `psql` | `make db-init` against an existing Postgres |
| golangci-lint v2.15.0 | `make lint` / `make check` |
| Helm 3 | chart lint / template (`make helm-check`) |

### Shortest paths

```bash
# Synthetic banking showcase (Postgres 19 + pgvector via Compose; no API key)
make demo

# Full local stack: factoryd, worker, Temporal, Temporal UI :8088
make dev-up
curl --fail --silent --show-error http://localhost:8080/healthz

# Against a Postgres you already run
make db-init
export AKF_TEST_ADMIN_DSN='postgres:///akf?host=/var/run/postgresql&sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
make test
```

Compose is for one developer machine (`AKF_DEV=1`, fixed passwords). Do not copy it as a shared template.

Full detail: [local development](local-development.md), [banking showcase](banking-showcase.md), [operations guide §2–5](../operations-guide.md).

---

## 3. Deploying

### Path choice

| Path | Runbook |
|---|---|
| Kubernetes (one Helm release = one workspace) | [install-kubernetes](install-kubernetes.md) |
| Serverless containers (Cloud Run, Knative, …) | [install-serverless](install-serverless.md) |
| Day-2 on the chart | [kubernetes-operations](kubernetes-operations.md) |
| Move to the next tag | [upgrade](upgrade.md) |

### Config and secrets (Helm)

Chart: `deployments/helm/akf`. It does **not** ship secret values.

| Secret (defaults) | Holds |
|---|---|
| `akf-database` (`url`) | `akf_app` DSN for factoryd + worker |
| `akf-database-installer` (`url`) | installer DSN for the migrate Job only |
| `env.extraSecret` / per-workload `*.extraSecret` | `GITHUB_APP_*`, tokens, webhook secret, Temporal API key, `env:` refs |

Required values: `workspaceId`, `knowledge.owner` / `repo`, Temporal address. Config lives in a ConfigMap (`config.extra` or `config.existingConfigMap`). See [install-kubernetes §2–3](install-kubernetes.md).

Identity: [control-api-identity](control-api-identity.md), [GitHub App](github-app.md), [remote MCP](remote-mcp.md).

### Database preflight and migrations

- Migrations: embedded SQL under `migrations/`, applied in name order, checksummed, advisory-locked. Applied by `kfactory init` / Helm pre-install|pre-upgrade Job (`/kfactory init`). Helm sets `AKF_MIGRATE_ON_START=0` on factoryd.
- Hosted gate (opt-in): `AKF_DB_PREFLIGHT=1` refuses anything but PG 19 + pgvector ≥ 0.8.7 + forced RLS checks. `kfactory preflight` is read-only.
- There are **no down migrations**. Rollback of a non-additive schema change is restore + older binary ([upgrade](upgrade.md), [backup-restore](backup-restore.md)).

Bootstrap to first search: [publication](publication.md) (workspace starts held; publish a validated tree, then resume).

---

## 4. Day-2 operations

### Health

| Endpoint | Process | Meaning |
|---|---|---|
| `GET /healthz` | factoryd (and worker on `AKF_HEALTH_ADDR`) | Process up; body includes version |
| `GET /readyz` | factoryd | Postgres ping; body may include `publication`, `mcp`, profile backlog |
| `GET /readyz` | worker | Ready after Postgres + forge ruleset check + Temporal |

```bash
# Kubernetes (release akf, namespace akf)
kubectl -n akf get deploy,pods,job -l app.kubernetes.io/instance=akf
kubectl -n akf exec deploy/akf-worker -- /kfactory publication status
kubectl -n akf exec deploy/akf-worker -- /kfactory version
```

More: [kubernetes-operations](kubernetes-operations.md).

### Telemetry — what to watch

- **OTLP:** set `OTEL_EXPORTER_OTLP_ENDPOINT` (and standard `OTEL_*`). Spans carry route / status / request id only — not queries or knowledge text.
- **Temporal SDK telemetry** rides the same OTLP export: `temporal_*` metrics from the `temporal-sdk-go` meter (watch `temporal_workflow_task_schedule_to_start_latency` and `temporal_activity_schedule_to_start_latency` for a worker backlog, `temporal_workflow_task_execution_failed` for nondeterminism) and `StartWorkflow` / `RunWorkflow` / `RunActivity` spans. Only the W3C trace context crosses into workflow and activity headers; no baggage.
- **Prometheus scrape:** `AKF_METRICS_ADDR` + `AKF_METRICS_TOKEN` (chart: `metrics.enabled`). Rules: `deployments/monitoring/prometheus-rules.yaml` (Helm PrometheusRule when enabled).
- **SLOs and alert responses:** [slo](slo.md).

High-signal series (not exhaustive):

| Metric / alert | Why |
|---|---|
| `akf_process_ready`, `AKFWorkerNotReady` | Worker cannot serve Temporal work |
| `akf_startup_retries_total{dependency}` | `database` / `forge` / `temporal` still failing at start |
| `akf_publication_queue_oldest_seconds`, `AKFPublicationQueueStuck` | Merges not promoting |
| `akf_http_requests_total` / latency burn alerts | API availability and retrieval latency |
| `akf_db_pool_*`, `AKFDBPool*` | Connection pool saturation |
| `akf_embedding_*`, `AKFEmbeddingErrors` | Opt-in vector path |
| `akf_investigation_steps_total`, `AKFInvestigationErrors` | Curator / investigation failures |
| `akf_publication_withheld_files`, `AKFPublicationWithheld` | A merged change without valid evidence is not served |
| `akf_background_panics_total`, `AKFBackgroundPanics` | A worker or factoryd loop keeps crashing |
| `akf_source_*`, `AKFSourceSyncFailing` | Connector / credential problems |

### Temporal: stuck or failed workflows

1. Confirm worker ready and pollers: `temporal task-queue describe --task-queue knowledge-curator-<ws>`.
2. List failures: `temporal workflow list --query "WorkflowId STARTS_WITH 'curate-<ws>-' AND ExecutionStatus='Failed'"`.
3. Inspect one: `temporal workflow show --workflow-id curate-<ws>-<gap>-<attempt>`.
4. Fix the cause; retry via factory: `kfactory curate resume <attempt-id>` or `kfactory curate start <gap-id>` (do not hand-send signals).
5. `temporal workflow terminate` is safe but blunt; reconciliation ends the attempt as transient. **Never** reset history to an earlier event.

Detail: [temporal](temporal.md), [investigation-recovery](investigation-recovery.md).

### Retries (where they live)

| Layer | Behaviour |
|---|---|
| Investigation activities | Temporal retries; exhausted → gap often back to `triaged`; drain retries transient results (see investigation-recovery) |
| Publication operations | Worker poll + `AKF_PUBLICATION_MAX_ATTEMPTS`; held ops wait for operator |
| Worker startup deps | Backoff + `akf_startup_retries_total`; do not restart workers to “fix” Temporal outages |
| Source sync | Consecutive failures in gauges; credential codes in `kfactory sources status` |

Pause new investigations without stopping publication: `AKF_PAUSE_INTAKE=1` on the worker.

---

## 5. Incident playbooks

Use with [slo](slo.md) alert responses. Publication emergencies: [rollback](rollback.md).

### A. Database connectivity or RLS errors

**Symptoms:** factoryd `/readyz` 503; worker `dependency=database`; empty results that look like “wrong workspace”; start refusal under `AKF_DB_PREFLIGHT=1`.

1. Confirm Postgres reachable from the pod network; check DSN secrets (`akf-database`).
2. Confirm role: `rolsuper` and `rolbypassrls` must be false for `akf_app` ([operations guide §5](../operations-guide.md#5-postgres)).
3. Watch pool alerts; size with the connection formula before raising `AKF_DB_MAX_CONNS`.
4. Do **not** point serving processes at the installer DSN. Do **not** route the installer or operator DSN through PgBouncer transaction pooling.
5. Run `kfactory preflight` (or enable `AKF_DB_PREFLIGHT=1`) after role / extension changes.

### B. Migration failure

**Symptoms:** Helm upgrade stuck on Job `akf-migrate`; `kfactory init` errors; factoryd migrate-on-start fails.

```bash
kubectl -n akf logs job/akf-migrate
```

| Error | Action |
|---|---|
| `migration <file> changed after it was applied` | Do not edit `schema_migrations`. Ship a **new** file; deploy an image whose checksum matches what was applied |
| `out-of-order migration <file>` | Rename to the next number above the highest applied file |
| workspace knowledge_repo / root mismatch | Config must match the stored workspace; moving repos means a **new** workspace_id |

Restore path if a non-additive migration broke the previous binary: [upgrade §Rolling back](upgrade.md), [backup-restore](backup-restore.md).

### C. Temporal unavailable

**Symptoms:** worker not ready / `dependency=temporal`; reviewer reject errors on factoryd; no investigations start.

| Process | Without Temporal |
|---|---|
| factoryd | Search, intake, merge-driven publication keep working; reviewer reject needs Temporal |
| factory-worker | Not ready for Temporal work; publication starts independently after Postgres, forge and source registry checks. See `/readyz/publication`. |
| `kfactory curate resume` | Dial fails |

Fix address / TLS / namespace / network policy (port 7233). Do not restart workers to clear an outage. After recovery, workflows resume; queued attempts dispatch from Postgres. Lost Temporal DB: point at a fresh namespace; attempts redispatched ([temporal](temporal.md), [backup-restore](backup-restore.md)).

### D. Embedding or LLM provider errors

**Embeddings**

- Alert `AKFEmbeddingErrors`. Lexical search keeps working.
- Vector / hybrid-rrf fall back with a label unless `SEARCH_VECTOR_STRICT=1` (then 503 `vector_unavailable`).
- Check `AKF_EMBEDDINGS_*` / secret mount and provider health ([retrieval](retrieval.md)).

**LLM / curator**

- No dedicated “model down” Prometheus alert; watch `AKFInvestigationErrors` and worker logs.
- Transient provider issues → attempt may end `no-proposal-transient` / gap stays triaged; drain retries later.
- Budget / policy / invalid output → `insufficient-evidence` with a stop code ([agentic-curator](agentic-curator.md)).
- Disable or lower model use via `curation.model`; deterministic extractors still run when configured.
- Set `AKF_PAUSE_INTAKE=1` during a prolonged outage to stop burning budgets.

### E. Curation PRs failing

1. `kfactory publication status` and the proposal / gap view (`GET /v1/gaps/{id}`, review API).
2. Gate / validation receipts: OKF, skills, data-access, evaluation suite ([publication](publication.md)).
3. GitHub App: permissions, installation, ruleset still blocking App bypass (`AKFBranchRulesetUnprotected`), webhook secret ([github-app](github-app.md)).
4. Stale base (`stale-base`): wait for next release or fix publication lag.
5. Parked / aged reviews: [investigation-recovery](investigation-recovery.md); resume with `kfactory curate resume`.

The factory never merges skills. Non-skill auto-merge only if explicitly enabled; `AKF_AUTO_MERGE_KILL=1` stops it.

### F. MCP clients cannot connect

| Mode | Check |
|---|---|
| Stdio (`factoryd -mcp`) | Needs `workspace.workspace_id` + `AKF_DATABASE_URL` and an initialized schema (`the factory schema is not installed` → run `kfactory init`); binds no port unless `-http`; Compose uses `factoryd-mcp` |
| Remote `/mcp` | Off by default; needs `mcp.http.enabled`, HTTPS `public_url`, TLS mode, OAuth issuer/JWKS, principal allowlist or `group_agents` ([remote-mcp](remote-mcp.md), [ADR 0007](../adr/0007-streamable-http-mcp.md)) |
| Auth | 401 → token / audience / allowlist; 403 `insufficient_scope`; 503 `authorization_unavailable` if JWKS unreachable |
| Ready | `/readyz` reports `mcp`: `disabled` \| `enabled` \| `degraded` |

No Prometheus alert for MCP connect failures; stdio has no server-side metrics ([slo](slo.md)).

---

## 6. Backup, restore and knowledge rollback

| Concern | Runbook |
|---|---|
| Postgres dump / PITR, rebuildable vs not, DR | [backup-restore](backup-restore.md) |
| Bad published release (hold → rollback → quarantine → resume) | [rollback](rollback.md) |
| Binary / schema on upgrade | [upgrade](upgrade.md) |

Restore in isolation. Replay post-backup erasures, revocations, withdrawals and quarantines and verify the audit chain **before** starting the private API. Follow the [restore procedure](backup-restore.md#restore-procedure-also-the-quarterly-drill) before connecting the worker or enabling public ingress.

Do not edit `published_sha` or pointer columns by hand.

---

## 7. Release procedure and rolling back a bad release

### Cut a release

1. Complete [release-checklist](../release-checklist.md) (human-owned boxes; do not tick the file in Git).
2. Merge to `main`. Push a semver tag `vMAJOR.MINOR.PATCH` that is an ancestor of `origin/main`.
3. `.github/workflows/release.yml`: verify (vet + race tests on PG 19) → cosign-signed binaries + multi-arch image to `ghcr.io` → Helm chart to `oci://ghcr.io/<owner>/charts/akf` → GitHub Release assets.

Verify artifacts before deploy (`cosign verify` on image and chart digest; blob bundles for binaries) — [operations guide §10–11](../operations-guide.md#10-ci-and-release).

### Roll back a bad software release

| Kind | Action |
|---|---|
| Chart / binary only (migrations were additive) | `helm rollback akf <revision>` — schema stays forward ([upgrade](upgrade.md)) |
| Non-additive migration / broken schema | Restore DB backup + older image ([backup-restore](backup-restore.md)) |
| Bad **knowledge** on the active pointer | Operator `kfactory publication hold` / `rollback` / `quarantine` ([rollback](rollback.md)) — does not revert Git |

---

## 8. Security upkeep

- Rotate DB passwords, bearer tokens, GitHub App key, webhook secret as in [kubernetes-operations §Rotate secrets](kubernetes-operations.md).
- Keep knowledge-repo ruleset + CODEOWNERS as in [github-app](github-app.md); App must not bypass.
- Dependency / vuln jobs: `govulncheck` in `.github/workflows/security.yml` (PRs, main, daily); gitleaks and gosec on CI. Act on alerts; do not add `#nosec` / gitleaks allows without PR justification (`AGENTS.md`).
- Audit: schedule `kfactory audit verify` (no Prometheus metric yet — [slo](slo.md)).
- Report vulns privately per [SECURITY.md](../../SECURITY.md).
- Checklist: [operations guide §11](../operations-guide.md#11-security-checklist).

---

## 9. Routine tasks checklist

Copy into an ops calendar; adjust cadence to the workspace.

**Daily / continuous**

- [ ] Alert board: worker ready, publication queue age, HTTP burn, DB pool, source sync
- [ ] `/readyz` 200 on factoryd (and worker health port)

**Weekly**

- [ ] `kfactory publication status` — held / quarantined / pending ops
- [ ] `kfactory sources status` — consecutive failures, expiring access
- [ ] Review SLA queue ([review-sla](review-sla.md))
- [ ] `kfactory audit verify`

**Per deploy / upgrade**

- [ ] Changelog + values render (`helm template` / `helm-check`)
- [ ] DB backup before migrate
- [ ] Rollout status; `/readyz`; publication status unchanged; smoke search with an agent token
- [ ] Verify cosign signatures on image/chart when deploying a new tag

**Quarterly**

- [ ] Backup restore drill timed against RTO ([backup-restore](backup-restore.md))
- [ ] Secret rotation exercise
- [ ] Re-read [manual steps before production](../operations-guide.md#manual-steps-before-production)

---

## 10. Open questions / gaps

Grounded in the repo; not invented product plans.

1. **No metric for audit verify** — operators must schedule CLI exit codes ([slo](slo.md)).
2. **No dedicated LLM-provider alert** — only investigation error rate / logs; embedding has `AKFEmbeddingErrors`.
3. **No MCP connect alert** — remote MCP failures are logs + `/readyz` `mcp=degraded`; stdio has no server metrics.
4. **No named `AKFTemporalDown` alert** — Temporal loss surfaces as worker not-ready / unavailable.
5. **First tagged release status** — [release-checklist](../release-checklist.md) still says pending the first tagged release; chart default image tag / GHCR path assumptions depend on that pipeline having run.
6. **Compose Temporal image** uses `temporalio/auto-setup` — documented as not for production ([temporal](temporal.md)).
7. **Proposed SLOs** in [slo](slo.md) are starting targets until a month of traffic is measured.
8. **Kind e2e / full `make demo`** need Docker; nested sandboxes may not run them (CI does).

### Notable operational risks

- Connection budget scales with replicas × `AKF_DB_MAX_CONNS` × workspaces; HPA maxReplicas must be in the formula.
- Losing Postgres loses audit, gaps, receipts, experience — Git alone cannot rebuild them.
- A force-pushed knowledge default branch can make rollback targets `history-diverged`.
- Serving with a superuser / `BYPASSRLS` role silently defeats workspace isolation.
- Enabling remote MCP or experience ingestion expands the attack and privacy surface; both are off by default.

---

## Related runbooks (by area)

Setup: [install-kubernetes](install-kubernetes.md) · [install-serverless](install-serverless.md) · [kubernetes-operations](kubernetes-operations.md) · [temporal](temporal.md) · [upgrade](upgrade.md) · [local-development](local-development.md) · [one-workspace](one-workspace.md) · [github-app](github-app.md) · [control-api-identity](control-api-identity.md) · [remote-mcp](remote-mcp.md) · [sources](sources.md) · [bulk-import](bulk-import.md)

Knowledge: [retrieval](retrieval.md) · [knowledge-lifecycle](knowledge-lifecycle.md) · [data-access](data-access.md)

Curation: [agentic-curator](agentic-curator.md) · [investigation-recovery](investigation-recovery.md) · [experience-ingestion](experience-ingestion.md) · [gap-discovery](gap-discovery.md) · [procedure-mining](procedure-mining.md) · [traces](traces.md) · [execution-replay](execution-replay.md) · [learning-metrics](learning-metrics.md) · [review-sla](review-sla.md)

Publication / recovery: [publication](publication.md) · [rollback](rollback.md) · [release-notifications](release-notifications.md) · [backup-restore](backup-restore.md)

Governance: [audit](audit.md) · [retention](retention.md) · [erasure](erasure.md) · [slo](slo.md)

Showcase: [banking-showcase](banking-showcase.md) · [banking-showcase-live](banking-showcase-live.md)
