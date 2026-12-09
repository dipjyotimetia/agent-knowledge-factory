# Install on Kubernetes

This runbook installs one workspace with the Helm chart in `deployments/helm/akf` and ends when an agent can search it. One release serves one workspace ([one process per workspace](one-workspace.md)). Upgrades are in the [upgrade runbook](upgrade.md), and running the install afterwards (scaling, rollouts, secret rotation, diagnosing pods) in [Kubernetes operations](kubernetes-operations.md). Temporal is in [Temporal](temporal.md).

The chart installs a `factoryd` Deployment and Service, a `factory-worker` Deployment, a ConfigMap, and a pre-install and pre-upgrade Job that runs `kfactory init` with the installer database role. It does not install PostgreSQL, Temporal or a secret manager, and it holds no secret values.

## What you need

- Kubernetes (1.30 or later recommended) and Helm 3. factoryd uses the `preStop` sleep action, which needs 1.30. The chart renders it only when the cluster reports 1.30 or later (on `helm template`, pass `--kube-version`), so on an older cluster factoryd stops without the endpoint-drain pause.
- The image and the chart. A release tag pushes `ghcr.io/dipjyotimetia/agent-knowledge-factory:<tag>` for linux/amd64 and linux/arm64, and the chart to `oci://ghcr.io/dipjyotimetia/charts/akf`. The chart's default image tag is its `appVersion`, which is the release tag. Before the first release, build and push the image yourself (`docker build -f deployments/Dockerfile .`) and set `image.repository` and `image.tag`, or `image.digest`.
- PostgreSQL, set up as in the next section.
- A Temporal frontend and a namespace for the factory.
- A GitHub knowledge repository with the layout in [operations guide section 3](../operations-guide.md#3-knowledge-repository-setup), and a GitHub App installed on it with the ruleset described in the [GitHub App runbook](github-app.md). The worker does not become ready until it sees a ruleset on the default branch that the App cannot bypass.

## 1. PostgreSQL

Requirements:

- **Version.** PostgreSQL 19 is the version CI, the release gate and Compose test ([ADR 0022](../adr/0022-postgresql-19-and-ann-recall.md)). Older major versions are not tested. The schema uses no SQL that only PostgreSQL 19 has. The full test suite has been observed to pass on PostgreSQL 16 with pgvector outside CI; that is an observation, not a support statement. On an older server, the text-search configurations PostgreSQL 19 added (`esperanto`, `estonian`, `polish`) are refused.
- **Extensions.** `vector` (pgvector 0.8.7 or later) and `pg_trgm`. The first migration runs `CREATE EXTENSION IF NOT EXISTS` for both. `vector` is not a trusted extension, so either the installer role may create it (a superuser, or the admin role of a managed service that allows pgvector), or an administrator runs both `CREATE EXTENSION` statements in the database before the install.
- **Installer role.** Owns the schema. The migration job uses it to apply migrations, grant the runtime role and create the workspace. The first migration also creates `akf_operator` without a login if it is missing, which needs `CREATEROLE`; otherwise create that role first. Connect it directly, not through PgBouncer in transaction mode: migrations hold a session advisory lock.
- **Runtime role `akf_app`.** Must exist before the install, because the grants name it. `LOGIN NOSUPERUSER NOBYPASSRLS`. factoryd and the worker refuse a superuser or a role that bypasses row-level security.
- **Operator role `akf_operator`.** A login used only from an operator workstation for publication control. It never goes into the chart's secrets.

As an administrator, with your own passwords from a secret manager:

```sql
CREATE DATABASE akf;
\c akf
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE ROLE akf_installer LOGIN PASSWORD '<installer-password>';
GRANT ALL ON DATABASE akf TO akf_installer;
GRANT ALL ON SCHEMA public TO akf_installer;
CREATE ROLE akf_app LOGIN PASSWORD '<app-password>' NOSUPERUSER NOBYPASSRLS;
GRANT CONNECT ON DATABASE akf TO akf_app;
GRANT USAGE ON SCHEMA public TO akf_app;
CREATE ROLE akf_operator LOGIN PASSWORD '<operator-password>' NOSUPERUSER NOBYPASSRLS;
GRANT CONNECT ON DATABASE akf TO akf_operator;
GRANT USAGE ON SCHEMA public TO akf_operator;
-- The installer grants akf_app membership to akf_operator.
GRANT akf_app TO akf_installer WITH ADMIN OPTION;
```

A superuser installer needs none of the grants to `akf_installer`. Whatever you choose, the runtime and operator roles must not be superusers.

Size `max_connections` with the formula in [Connection sizing and PgBouncer](../operations-guide.md#connection-sizing-and-pgbouncer). Back the database up as in [backup and restore](backup-restore.md) before the first upgrade.

## 2. Secrets

The chart reads three Secrets by name. The names below are the chart defaults. Create them with your secret manager in production; the commands show the names and keys with placeholder values.

| Secret | Key | Used by | Holds |
|---|---|---|---|
| `akf-database` (`env.databaseUrlSecret`) | `url` | factoryd, worker | `akf_app` connection URL |
| `akf-database-installer` (`env.installerDatabaseUrlSecret`) | `url` | migration job only | installer connection URL |
| any name, set as `env.extraSecret` | one key per variable | factoryd, worker, migration job | GitHub App values, bearer tokens, the webhook secret, keys named by `env:` references |
| optional, `factoryd.extraSecret`, `worker.extraSecret`, `migrate.extraSecret` | one key per variable | that workload only, in addition to `env.extraSecret` | the same kinds of keys, split by the process that uses them |

```bash
kubectl create namespace akf
kubectl -n akf create secret generic akf-database \
  --from-literal=url='postgres://akf_app:<app-password>@<db-host>:5432/akf?sslmode=require'
kubectl -n akf create secret generic akf-database-installer \
  --from-literal=url='postgres://akf_installer:<installer-password>@<db-host>:5432/akf?sslmode=require'
kubectl -n akf create secret generic akf-runtime \
  --from-literal=GITHUB_APP_ID='<app-id>' \
  --from-literal=GITHUB_APP_INSTALLATION_ID='<installation-id>' \
  --from-file=GITHUB_APP_PRIVATE_KEY=<path-to-app-private-key.pem> \
  --from-literal=GITHUB_WEBHOOK_SECRET='<webhook-secret>' \
  --from-literal=AKF_AGENT_TOKEN='<random value of at least 32 bytes>'
```

Every key of `env.extraSecret` becomes an environment variable of the same name. Add `TEMPORAL_API_KEY` for Temporal Cloud, and the variable an `env:` reference names, for example `AKF_AUDIT_HMAC_KEY` for `audit.hmac_key_ref: env:AKF_AUDIT_HMAC_KEY`. To mount a secret as a file instead (with `extraVolumes` and `extraVolumeMounts`), point the reference at it, for example `publication.github.private_key_ref: file:/run/secrets/akf/github-app.pem` or `audit.hmac_key_ref: file:/run/secrets/akf/audit-key`; see [secret references](../security.md#secret-references) for the fields that accept `file:`. The migration job gets the same variables, so `kfactory init` resolves the same references.

`env.extraSecret` is loaded into factoryd, the worker and the migration job alike. To give each process only what it uses, leave it empty and set per-workload Secrets instead: `worker.extraSecret` with the GitHub App values, source tokens, the model key and `TEMPORAL_API_KEY`; `factoryd.extraSecret` with the bearer tokens named by `token_env`, `GITHUB_WEBHOOK_SECRET` and `TEMPORAL_API_KEY`; and `migrate.extraSecret` with the keys the config's `env:` references name at `kfactory init` (for example `AKF_AUDIT_HMAC_KEY`). A key factoryd's config resolves (such as an `env:` webhook or audit key) must be in factoryd's Secret too. A workload gets both `env.extraSecret` and its own Secret when both are set. Optional Secrets: `env.embeddingSecret` (key `key`) for an embeddings provider, and `metrics.tokenSecret` (key `token`) when `metrics.enabled` is set.

## 3. Values

A minimal values file:

```yaml
workspaceId: acme-platform
knowledge:
  owner: acme
  repo: platform-knowledge
  branch: main
env:
  extraSecret: akf-runtime
temporal:
  address: temporal-frontend.temporal.svc:7233
  namespace: akf
config:
  extra:
    tokens:
      - token_env: AKF_AGENT_TOKEN
        workspace_id: acme-platform
        role: agent
        actor_id: platform-agent
```

`config.extra` holds every other top-level key of the config file ([YAML fields](../operations-guide.md#yaml-fields)). The first release needs pinned `sources` and a retrieval suite (`curation.retrieval_cases`), as the [publication runbook](publication.md) says. To manage the whole file yourself, put it in a ConfigMap with key `config.yaml` and set `config.existingConfigMap`.

These values have no safe default. The render fails with a message until they are set:

| Value | Message names |
|---|---|
| `workspaceId` | `set workspaceId` |
| `knowledge.owner`, `knowledge.repo` (worker enabled, no `config.existingConfigMap`) | `set knowledge.owner and knowledge.repo` |
| `worker.extraSecret` or `env.extraSecret` (worker enabled) | `set worker.extraSecret (or the shared env.extraSecret)` |
| `metrics.tokenSecret` (metrics enabled) | `metrics.enabled needs metrics.tokenSecret` |

Other settings a production install usually changes:

- `replicaCount: 2` and `factoryd.pdb.enabled: true`, or `factoryd.autoscaling`.
- `logFormat: json` and `logLevel` (`AKF_LOG_FORMAT`, `AKF_LOG_LEVEL`).
- `temporal.tls.*` with `extraVolumes` and `extraVolumeMounts` for Temporal mTLS. The same two values mount the remote MCP certificate and key (`mcp.http.tls.mode: server`) or a CA bundle. With factoryd terminating TLS, set `factoryd.probeScheme: HTTPS`.
- `ingress.enabled`, `imagePullSecrets`, `podAnnotations` and `podLabels`. `serviceAccount.create` defaults to true: factoryd and the worker run under a dedicated ServiceAccount with no token mounted, which you can annotate for workload identity. Set it to false (and optionally `serviceAccount.name`) to keep the previous behaviour of the namespace `default` account. The migration job uses the namespace `default` account unless `create` is false and `name` is set, because its pre-install hook runs before the chart's account exists.
- `networkPolicy.enabled` (off by default) installs NetworkPolicies: every pod of the release denies ingress and egress except DNS and `networkPolicy.egress` (by default Postgres on 5432, Temporal on 7233 and HTTPS to public IPv4 addresses outside link-local, so not to cloud metadata); factoryd's API port admits `networkPolicy.apiFrom` (any source when empty) and the metrics port `networkPolicy.metricsFrom`. Narrow the egress rules to your Postgres and Temporal with `to:` selectors, add OTLP ports if you export traces, and add an IPv6 block if your providers are reached over IPv6. It needs a CNI that enforces NetworkPolicy. On the first install the migration hook runs before the policies exist.
- `worker.resources`. The default memory limit, 2Gi, follows the guidance of about 3 x `AKF_FORGE_MAX_TREE_BYTES` (512 MiB) plus the index build ([large knowledge repositories](publication.md#large-knowledge-repositories)).

`deployments/helm/akf/ci/full-values.yaml` turns on every optional feature; it is a render test with placeholder names, not a production file.

## 4. Install

```bash
helm install akf oci://ghcr.io/dipjyotimetia/charts/akf --version <chart-version> \
  --namespace akf -f values.yaml
# or, from a checkout:
helm install akf deployments/helm/akf --namespace akf -f values.yaml
```

A package that a release pushes to GHCR, the chart (`charts/akf`) and the image, is private until its owner changes the package visibility in the GitHub package settings. Until then `helm install oci://...` and image pulls fail with an authorization error unless you `helm registry login ghcr.io` (and set `imagePullSecrets`) with a token that can read packages, or install from a checkout.

Helm first creates a hook copy of the config and runs the migration job: migrations, grants and the workspace row. Then it creates the ConfigMap and the Deployments. The pods carry a checksum of the config, so a later config change rolls them.

```bash
kubectl -n akf get pods -l app.kubernetes.io/instance=akf
kubectl -n akf logs deploy/akf-worker
```

factoryd is ready when PostgreSQL answers. It connects to Temporal on first use, so it serves search, context and intake while Temporal is down; reviewer actions fail until Temporal answers. The worker is ready only after it has reached PostgreSQL, a compliant ruleset and Temporal, and logs `dependency not ready; retrying` with the dependency's name until then ([worker startup](../operations-guide.md#worker-startup-and-replicas)). If the migration job fails, read its log with `kubectl -n akf logs job/akf-migrate`; Helm keeps a failed job.

## 5. Publish the first release

Every new workspace starts held. Search answers 503 `retrieval_unavailable` until an operator publishes a release.

1. Queue the held bootstrap and read the state. The worker pod has the config, the runtime role and the GitHub App values:

   ```bash
   kubectl -n akf exec deploy/akf-worker -- /kfactory index --bootstrap
   kubectl -n akf exec deploy/akf-worker -- /kfactory publication status
   ```

   Expect `mode held`. The worker validates the default-branch head and records a receipt.
2. On an operator workstation, with the release's `kfactory` binary, the same config file (`kubectl -n akf get configmap akf-config -o jsonpath='{.data.config\.yaml}'`), `AKF_OPERATOR_ID` (or `operator.actor_id`) and `AKF_OPERATOR_DATABASE_URL` for the `akf_operator` role, inspect the receipt and resume as the [publication runbook](publication.md#bootstrap-verification-and-first-activation) describes. Publication control runs only there, never in the pods.
3. Point the GitHub App webhook at `https://<factory-host>/v1/github/webhook` ([GitHub App runbook](github-app.md#webhook)).

## 6. An agent searches

```bash
kubectl -n akf port-forward svc/akf-factoryd 8080:8080
curl --fail -s http://127.0.0.1:8080/readyz
curl --fail -s -H "Authorization: Bearer <agent token>" 'http://127.0.0.1:8080/v1/search?q=<query>'
```

A result lists items of the active release. Agents connect over the HTTP API, stdio MCP or remote MCP ([remote MCP runbook](remote-mcp.md)).

## Try it on kind

`deployments/kind/e2e.sh` runs the whole install on a local [kind](https://kind.sigs.k8s.io) cluster with throwaway PostgreSQL and Temporal, and needs no GitHub App: it builds the image, installs the chart with `deployments/kind/values-e2e.yaml`, checks the API through the Service, upgrades, restarts factoryd without dropping a request and checks that both processes stop on SIGTERM inside their grace period. CI runs it on every pull request (`kind-e2e` in `.github/workflows/ci.yml`). Set `KEEP_CLUSTER=1` to keep the cluster for exploration. The worker there runs with `AKF_DEV=1` to skip the branch-ruleset check; do not copy that to a real install.

## Uninstall

`helm uninstall akf` removes the Deployments, the Service and the ConfigMap. It does not touch the database or the knowledge repository.
