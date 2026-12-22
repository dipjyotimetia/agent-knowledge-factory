# Operations guide

This is how to install and run the Agent Knowledge Factory as the code in this repository behaves. Commands, routes, flags, and variable names below are the ones the programs actually read. Shorter notes live in `docs/runbooks/local-development.md`, `docs/runbooks/github-app.md`, and `docs/security.md`.

## 1. Overview and architecture

Git is the source of truth for approved knowledge. Postgres holds operational state and a rebuildable full-text index. Temporal runs durable investigation, drain and retention workflows.

| Binary | Path | Role |
|---|---|---|
| `factoryd` | `cmd/factoryd` | HTTP control API. With `-mcp` it serves MCP on stdio instead; `-mcp -http` serves both. |
| `factory-worker` | `cmd/factory-worker` | Temporal worker on a workspace-scoped task queue. Dispatches attempts and processes durable release requests. |
| `kfactory` | `cmd/kfactory` | Operator CLI, including `curate`, `audit verify`, and `publication` (hold, rollback, resume, quarantine). |

MCP, `POST /v1/gaps` and `kfactory gaps report` store gaps and enqueue canonical investigation attempts. The worker opens PRs for human review in GitHub. Signed GitHub events, manual merge hints, periodic reconciliation and `kfactory index` enqueue release operations. See the [architecture guide](architecture.md), [publication runbook](runbooks/publication.md) and [investigation recovery runbook](runbooks/investigation-recovery.md).

## 2. Prerequisites

- Go 1.27.5. The module language version is 1.26.0.
- PostgreSQL 17, 18 or 19 with the `vector` (pgvector) and `pg_trgm` extensions for the factory database. CI tests all three; Compose uses Postgres 19, and so does Temporal's own database in Compose ([ADR 0027](adr/0027-simpler-runtime-for-v0.1.md)). Older versions are refused by the preflight ([PostgreSQL version](#postgresql-version)).
- Docker, only for `make dev-up`.
- golangci-lint v2.15.0 for `make lint`.
- A separate GitHub repository for approved knowledge. The banking repository `dipjyotimetia/distributed-systems` is read-only evidence. The factory does not write to it.
- For a live curator: a GitHub App installed on the knowledge repository only, and Temporal reachable at `TEMPORAL_ADDRESS`.

Local binaries:

```bash
make build
# writes bin/factoryd, bin/factory-worker, and bin/kfactory
```

`factory-worker --check` prints the version and exits without dialing Temporal.

## 3. Knowledge repository setup

The publisher reads one repository: `workspace.knowledge_owner` and `workspace.knowledge_repo` in the YAML config (`examples/banking/config.yaml` is the sample). A `knowledge_repo` value of `owner/name` fills both fields when `knowledge_owner` is empty. `GITHUB_KNOWLEDGE_OWNER` and `GITHUB_KNOWLEDGE_REPO` override those fields at process start. They are not a second source the publisher consults on its own (`internal/publish/from_config.go`).

Local mode replaces the repository with a folder: set `workspace.knowledge_dir` (or `AKF_KNOWLEDGE_DIR`) and leave `knowledge_owner` and `knowledge_repo` empty. No GitHub App is needed, no worker runs, and the curator opens no pull request. Publish with `kfactory index --bootstrap --run`, then `kfactory publication resume`. The release gate and its evidence rules are unchanged. See [Getting started](getting-started.md) and [ADR 0027](adr/0027-simpler-runtime-for-v0.1.md).

### Layout

Match `examples/banking/fixture-knowledge`:

- `index.md` with `okf_version: "0.3"` at the repository root.
- Concept files in directories such as `events/`. The banking fixture uses `events/movement-lifecycle.md`, not a `concepts/` directory.
- Agent Skills under `skills/<name>/SKILL.md`. The sample skill is `skills/movement-event-dedupe/SKILL.md`. `scripts/noop.sh` is inventoried and is never executed.

`kfactory validate` checks that tree:

```bash
go run ./cmd/kfactory validate examples/banking/fixture-knowledge
```

`workspace.knowledge_root` identifies a local fixture when needed. The worker reads complete trees by immutable commit from GitHub.

### CODEOWNERS and ruleset

The CODEOWNERS file and the default-branch ruleset for the knowledge repository are specified once, in the [GitHub App runbook](runbooks/github-app.md). Do not add the GitHub App to `CODEOWNERS` and do not let it bypass the ruleset. Non-skill auto-merge is off unless `publication.auto_merge_non_skill` is set, and `AKF_AUTO_MERGE_KILL=1` stops it.

The factory opens the pull request with base set to that branch (`internal/publish/github.go`). A push webhook reconciles only `refs/heads/<that branch>`.

## 4. GitHub App

Create the app in the organization that owns the knowledge repository. Install it on that repository only.

Permissions:

- Contents: read and write.
- Pull requests: read and write.
- Metadata: read.

No Administration permission. The publisher refuses any URL ending in `/merge` or containing `/merges`.

Subscribe the app to:

- Pull requests. `closed` with `merged: true` signals a merge. `closed` without a merge signals rejection. `synchronize` asks the workflow to revalidate the head.
- Pushes. A push to `refs/heads/<default branch>` calls `Reconcile`.

Webhook:

- Payload URL: `https://<factory-host>/v1/github/webhook`
- Content type: JSON.
- Secret: the same value as `GITHUB_WEBHOOK_SECRET`.

The route checks `X-Hub-Signature-256` with HMAC-SHA256 (`internal/api/webhook.go`). An empty secret, a missing signature, or a mismatch returns 401. A missing `X-GitHub-Delivery` returns 400. A repeated delivery id returns `{"status":"duplicate"}` and does not signal again. The route is not behind the bearer-token middleware.

Private key: set `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, and `GITHUB_APP_PRIVATE_KEY`. `GITHUB_APP_PRIVATE_KEY` is the PEM text, not a file path. To read the key from a mounted file instead, set `publication.github.private_key_ref: file:/run/secrets/github-app.pem` (any `env:NAME` works too); the default is `env:GITHUB_APP_PRIVATE_KEY`. With `GITHUB_APP_ID` set, a key that does not resolve stops the process at start. `internal/publish/app_token.go` parses that string with `ParseRSAPrivateKeyFromPEM`. Keep it in the process environment or a secret manager. Do not commit it. If `GITHUB_APP_ID` is empty, the publisher uses `GITHUB_APP_TOKEN` instead, which is only for a local stand-in.

`GITHUB_API_URL` defaults to `https://api.github.com` when unset.

Evidence reads use `GITHUB_READONLY_TOKEN` when a source's `credential_ref` is `env:GITHUB_READONLY_TOKEN`. A source that names a `credential_ref` whose variable is unset fails with `credential-unavailable` and is not read anonymously. For a public read of a pinned SHA without a token, leave `credential_ref` empty. The banking source allowlist is `api.github.com` and `contracts/avro/` at pin `8e6680d683ac728f0f089bd60e4a96576ab4ed45`.

## 5. Postgres

The API role must not be a superuser and must not have `BYPASSRLS`. Compose creates it in `deployments/postgres-init/01-app-role.sql`:

```sql
CREATE ROLE akf_app LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
GRANT CONNECT ON DATABASE akf TO akf_app;
```

The password `akf` is a local default. Do not reuse it outside Compose. `make db-init` creates the same `akf_app` role and a local `akf_operator` login (same password, local only) against a local `akf` database.

Publication control needs a second role, `akf_operator`. It is a member of `akf_app`, so it can do everything the runtime can, and it is the only role that may lift a publication hold, write quarantines, or record rollback, resume and quarantine events. The runtime role is never a member of it. The baseline migration creates the role without a login if it is missing. Give it a login and a secret password in your own secret manager:

```sql
ALTER ROLE akf_operator LOGIN PASSWORD '<from your secret manager>' NOSUPERUSER NOBYPASSRLS;
GRANT CONNECT ON DATABASE akf TO akf_operator;
```

`GrantAppRole` (run by `factoryd` with the installer URL) grants the operator role its extra privileges when the role exists. If your installer cannot create roles, a superuser can create `akf_operator` before the first start. Until it exists only a superuser can resume a hold.

Use two URLs:

- `AKF_INSTALLER_DATABASE_URL` runs migrations and `kfactory init`. `factoryd` also calls `GrantAppRole`, which grants `akf_app` DML on the operational tables and revokes `schema_migrations`.
- `AKF_DATABASE_URL` is the connection for HTTP, MCP search, the worker, and `kfactory` commands that read or write as the workspace. Point this at `akf_app`.

The schema is the baseline migrations `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`, one file per subsystem, applied in name order by `factoryd` when the installer URL is set, and by `kfactory init`. Later SQL files in `migrations/` are applied in order after them. The workspace tables use `ENABLE ROW LEVEL SECURITY` and `FORCE ROW LEVEL SECURITY`. Policies compare `workspace_id` (or `id` on `workspaces`) to `current_setting('akf.workspace_id', true)`. The request path sets that inside the transaction (`internal/storage/postgres/db.go`).

Check the role and the policies:

```sql
SELECT rolname, rolsuper, rolbypassrls
FROM pg_roles
WHERE rolname = 'akf_app';

SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relkind = 'r'
ORDER BY c.relname;
```

`rolsuper` and `rolbypassrls` must be false. `relrowsecurity` and `relforcerowsecurity` must be true on the operational tables. A superuser still bypasses RLS, which is why the API must not use the installer role.

Create the workspace with the installer URL:

```bash
export AKF_INSTALLER_DATABASE_URL="postgres:///akf?host=/var/run/postgresql&sslmode=disable"
export AKF_CONFIG=examples/banking/config.yaml
go run ./cmd/kfactory init --workspace banking-demo
```

`init` writes `workspace_id`, `display_name`, `knowledge_repo`, `knowledge_root`, and `retention_days` from the config. It stores the full owner and repository when configured. On a workspace that already exists, `init` applies a changed `display_name` and a changed non-zero `retention_days` and prints them (`workspace <id> already initialized; updated retention_days 30 -> 90`). A different `knowledge_repo` (compared case-insensitively) or `knowledge_root` is an error; `init` never changes them, the published pointer or any hold.

### PostgreSQL version

The factory runs on PostgreSQL 17, 18 or 19 with pgvector 0.8.7 or later ([ADR 0027](adr/0027-simpler-runtime-for-v0.1.md), which widened [ADR 0022](adr/0022-postgresql-19-and-ann-recall.md)). CI runs the full suite on all three; the release job and Compose use 19. On 17 and 18 the text-search configurations added in 19 (`esperanto`, `estonian`, `polish`) are refused. With `AKF_DB_PREFLIGHT=1` (hosted deployments) every process refuses a major version outside 17 to 19 and a pgvector older than 0.8.7 before it migrates or serves; the refusal names Compose (`make demo-postgres` or `docker compose -f deployments/compose.yaml up -d postgres`) as the local path that matches CI. `kfactory preflight` reports the same checks without changing anything ([database preflight](runbooks/install-serverless.md#database-preflight)). The switch is off by default, so local and Helm installs behave as before.

The database needs the extensions `vector` (pgvector) and `pg_trgm`. `migrations/001_foundation.sql` runs `CREATE EXTENSION IF NOT EXISTS` for both, so the installer role must be allowed to create them, or an administrator creates them first; `vector` is not a trusted extension. The installer role also creates `akf_operator` without a login when it is missing, and grants `akf_app` to it. `akf_app` must exist before the first migration. The [install runbook](runbooks/install-kubernetes.md#1-postgresql) has the SQL.

Raise `maintenance_work_mem` before any HNSW rebuild (`REINDEX INDEX CONCURRENTLY knowledge_ann_embeddings_hnsw`).

PostgreSQL 19 compresses new TOAST data with LZ4 by default and adds `esperanto`, `estonian` and `polish` to the text-search configurations `SEARCH_TEXT_SEARCH_CONFIG` accepts. Use SCRAM, not MD5, password authentication for the app and operator roles.

### Connection sizing and PgBouncer

Every process opens its own pool of up to `AKF_DB_MAX_CONNS` connections (default 8, range 2 to 200). One release serves one workspace, so the connections one workspace needs at peak are:

```
workspace = (factoryd replicas + worker replicas) * AKF_DB_MAX_CONNS + 2 (kfactory, migration job)
server    = sum of workspace over every release on the server + superuser_reserved_connections + headroom
```

With the chart defaults (1 factoryd, 1 worker, 8 each) a workspace needs 18. Ten workspaces with 2 factoryd and 2 workers each at 8 need 330, more than the default `max_connections` of 100. Size it with a margin, or put PgBouncer in front. With the factoryd HPA, use `maxReplicas`, not the current count. Watch `akf_db_pool_connections{state="acquired"}` against `{state="max"}` and `akf_db_pool_waited_acquires_total`: the `AKFDBPool*` alerts fire on sustained saturation, waiting and cancelled acquisitions.

`AKF_DB_MAX_CONNS` sets only the pool's ceiling. pgx reads the other pool settings from the database URL, so `AKF_DATABASE_URL` can carry `pool_min_conns`, `pool_max_conn_idle_time` (for example `30s`, so an idle instance gives connections back) and `pool_max_conn_lifetime`. On serverless platforms the instance count, not the replica count, multiplies connections: cap the platform's maximum instances, keep `AKF_DB_MAX_CONNS` at 2 to 4, and put PgBouncer in front ([serverless](runbooks/install-serverless.md)).

Statement timeouts bound a slow statement but not a held connection: factoryd defaults to 15s per statement, the worker to 5m (`AKF_DB_STATEMENT_TIMEOUT`). Candidate staging, the bulk path, opts out per call and has no limit.

**PgBouncer in transaction pooling mode is safe for `akf_app`** (factoryd and the worker), with the settings below. This was checked against the code:

- Workspace scoping (`akf.workspace_id`), source authorization tags (`akf.authz_tags`), `statement_timeout` and `pg_trgm.similarity_threshold` are all set with `set_config(name, value, true)`, which is local to the transaction, inside the transaction that runs the query (`WithWorkspace` and `WithWorkspaceSnapshot` in `internal/storage/postgres`). Nothing sets a session-level value, so a server connection handed to another client carries no workspace. A query outside a transaction sees an empty `akf.workspace_id` and row-level security returns nothing: it fails closed.
- Locks used at runtime are `pg_advisory_xact_lock` (transaction scoped). There is no `LISTEN`/`NOTIFY`, `WITH HOLD` cursor or temporary table.
- pgx caches prepared statements per connection by default. Use PgBouncer 1.21 or later with `max_prepared_statements` above 0 (for example 200), or add `default_query_exec_mode=exec` to `AKF_DATABASE_URL` for an older PgBouncer.
- Keep `CheckUnprivileged` meaningful: PgBouncer must log in as `akf_app`, not as a superuser, so row-level security still applies.

Do **not** route these through transaction pooling; connect them directly or through a session-mode pool:

- The installer connection (`AKF_INSTALLER_DATABASE_URL`, `kfactory init`, the migration job). `Migrate` holds a session advisory lock (`pg_advisory_lock`) across files.
- The operator connection (`AKF_OPERATOR_DATABASE_URL`) is low volume; direct is simplest.

With PgBouncer, the server budget is PgBouncer's `default_pool_size` per database and user, not the sum of client pools. Keep each process's `AKF_DB_MAX_CONNS` small (4 to 8) and set PgBouncer `max_client_conn` above the workspace formula. `server_reset_query` is not used in transaction mode and is not needed.

## 6. Temporal

### Local

```bash
make dev-up
```

`deployments/compose.yaml` starts:

- Postgres 19 for the factory, published on port 5432.
- Postgres 19 for Temporal only (`temporal-postgres`).
- Temporal `temporalio/auto-setup:1.29.1` with `DB=postgres12`, `POSTGRES_SEEDS=temporal-postgres`, frontend on port 7233.
- Temporal UI on port 8088.
- `factoryd` on port 8080, with `TEMPORAL_ADDRESS=temporal:7233`.
- `factory-worker`, same Temporal address, entrypoint `/factory-worker`.

`factoryd-mcp` is not part of `make dev-up`. It is the attached MCP process. See section 8.

`make dev-down` stops the stack. Tracing is not implemented. There is no collector in Compose.

From the host, outside Compose:

```bash
export TEMPORAL_ADDRESS=localhost:7233
export TEMPORAL_NAMESPACE=default
export TEMPORAL_TASK_QUEUE=knowledge-curator
```

An empty `TEMPORAL_NAMESPACE` becomes `default`. The queue prefix defaults to `knowledge-curator`. The worker appends `-<workspace>`. Workflow IDs use `curate-<workspace>-<gap>-<attempt>`.

When `TEMPORAL_ADDRESS` is unset, the worker stays idle. The API can still accept durable release requests when it has a configured workspace and database.

### Production

The [Temporal runbook](runbooks/temporal.md) covers running Temporal, the investigation workflow and the batch jobs, inspecting them with the `temporal` CLI, and outages.

Point `TEMPORAL_ADDRESS` at the frontend. Set `TEMPORAL_NAMESPACE` to the namespace you created.

Temporal Cloud API key:

```bash
export TEMPORAL_ADDRESS=<namespace>.tmprl.cloud:7233
export TEMPORAL_NAMESPACE=<namespace>
export TEMPORAL_API_KEY=<api-key>
```

`TEMPORAL_API_KEY` selects `NewAPIKeyStaticCredentials` (`internal/workflows/temporal.go`). The SDK turns on TLS for that credential.

mTLS, cert and key together:

```bash
export TEMPORAL_TLS_CERT=/path/to/client.pem
export TEMPORAL_TLS_KEY=/path/to/client.key
export TEMPORAL_TLS_CA=/path/to/ca.pem
export TEMPORAL_TLS_SERVER_NAME=<frontend-name>
```

`TEMPORAL_TLS_CERT` and `TEMPORAL_TLS_KEY` must both be set or both be empty. Those values are file paths. `TEMPORAL_TLS_CA` is a PEM file of CA certificates. `TEMPORAL_TLS_SERVER_NAME` is the TLS server name. `factoryd`, `kfactory`, and `factory-worker` share this dial. factoryd connects lazily, on the first reviewer reject that needs Temporal, so it starts and serves while Temporal is down; without `TEMPORAL_ADDRESS`, a reject answers 503. The Helm chart sets the same Temporal variables on both Deployments (`temporal.*`).

Outside `AKF_DEV`, factoryd refuses to start when `AKF_DATABASE_URL` is empty, `workspace.workspace_id` is empty, or a token's `token_env` is unset. The worker and `kfactory`, which load the same file, only warn about an unset `token_env`.

Run one `factory-worker` (or more) against the same task queue, with `AKF_DATABASE_URL`, `AKF_CONFIG`, and the GitHub App environment set. The worker exits if `workspace.knowledge_owner` or `workspace.knowledge_repo` is empty, and in local mode.

#### Worker startup and replicas

Invalid configuration stops the worker at once: a config file that does not parse, a malformed `AKF_DATABASE_URL`, `TEMPORAL_TLS_*` files that cannot be read, `AKF_REQUIRE_BRANCH_RULESET=0` without `AKF_DEV`, or a forge that is not the GitHub App. The process settings in the table below (`AKF_METRICS_*`, `AKF_HEALTH_ADDR`, `AKF_STARTUP_RETRY_TIMEOUT`, `AKF_WORKER_STOP_TIMEOUT`, `AKF_RETENTION_BATCH`, `AKF_REQUIRE_BRANCH_RULESET`, `TEMPORAL_*`, `AKF_FORGE_*` and `AKF_GITHUB_*`) are checked when the configuration loads, so a malformed one also stops factoryd and every `kfactory` command that loads the configuration, and a worker without `TEMPORAL_ADDRESS` checks them before it idles. An unreachable dependency does not. The worker retries Postgres, then the default-branch ruleset check, then the Temporal dial, with backoff from 1s doubling to 1m, and logs `dependency not ready; retrying` with the dependency name each time. Until all three succeed and polling has started, `/readyz` answers 503, `akf_process_ready` is 0, and the worker runs no loop and no activity. A ruleset that the App can bypass is retried the same way, so fixing the ruleset on GitHub brings the worker up without a restart. `AKF_STARTUP_RETRY_TIMEOUT` bounds the total wait.

More than one worker replica per workspace is safe. Each loop was checked for it:

| Loop | Why it is safe with several replicas |
|---|---|
| Publication (`pollPublications`) | Claims one operation with `FOR UPDATE SKIP LOCKED` and a lease token. Every later write checks the token (`ErrStale`), and moving the pointer reads the persisted hold and generation |
| Reconcile enqueue (`enqueueReconciliation`) | Locks the workspace row and reuses a pending `reconcile` operation; a partial unique index allows only one |
| Attempt dispatch (`pollInvestigations`) | Temporal accepts each attempt's workflow id once (`REJECT_DUPLICATE`); a duplicate start is ignored |
| Source registry (`Reconcile` at start) | Runs under a transaction advisory lock per workspace |
| Batch jobs (`jobs.Runner`) | One row per job in `scheduled_jobs`; a claim takes a lease token only when the job is due and unleased, every renewal and the finish check the token, and a lost lease cancels the run |
| Activities and workflows | Distributed by Temporal |

Replicas still multiply database connections (each opens up to `AKF_DB_MAX_CONNS`) and GitHub ruleset checks (one per replica every 6 hours), and two replicas may validate two queued operations at once; the generation check lets only one promote. During a rolling update that changes `sources:`, the last worker to start wins the source registry, so roll workers to completion.

## 7. Environment variables and config fields

Process environment overrides the YAML file passed with `-config`, `--config`, or `AKF_CONFIG`. `AKF_DEV` must be `1`, `true`, `yes`, or `on` before `dev_tokens` are loaded. Leave it unset outside a local demo.

### Process environment

| Variable | Meaning | Default | Example |
|---|---|---|---|
| `AKF_CONFIG` | YAML config path | empty, flags still work | `examples/banking/config.yaml` |
| `AKF_HTTP_ADDR` | HTTP listen address | `:PORT` when `PORT` is set, else `http_addr` in YAML, else `:8080` | `:8080` |
| `PORT` | Listen port injected by Cloud Run, Knative and similar platforms. Used only when `AKF_HTTP_ADDR` is empty; it wins over `http_addr` | unset | `8080` |
| `AKF_CONFIG_YAML` | The whole YAML config inline, for platforms that cannot mount a file (App Runner, ECS without a volume). Same schema and strict parsing as the file. Setting it together with `AKF_CONFIG` or `-config` stops the process | unset | see [serverless](runbooks/install-serverless.md) |
| `AKF_DEV` | Load `dev_tokens` from YAML and relax the development-only checks (role check, branch ruleset opt-out, loopback hosts, plain-http MCP on loopback). factoryd and factory-worker log a `WARNING: AKF_DEV is enabled` line at error level at startup, so `AKF_LOG_LEVEL=error` does not hide it; kfactory prints one to stderr | off | `1` only on a laptop |
| `AKF_WORKSPACE_ID` | The one workspace this process serves. Must equal `workspace.workspace_id` when both are set ([one process per workspace](runbooks/one-workspace.md)) | `workspace.workspace_id` | `banking-demo` |
| `AKF_LOG_FORMAT` | `json` writes JSON logs to stderr from factoryd and factory-worker. Anything else is text | `text` | `json` |
| `AKF_LOG_LEVEL` | Lowest level factoryd and factory-worker log: `debug`, `info`, `warn` or `error`. Any other value logs at `info` and the process logs a warning | `info` | `warn` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP/HTTP collector for traces and metrics. Empty disables export. Standard `OTEL_*` variables apply | unset | `http://otel-collector:4318` |
| `CURATION_INTERVAL` | Go duration of the worker's `curation` batch job | `24h` | `6h` |
| `AKF_EMBEDDINGS_PROVIDER` | Embeddings provider, `hash` (deterministic, local) or `openai` (OpenAI-compatible). Overrides `embeddings.provider`. Empty disables embeddings | empty | `openai` |
| `AKF_EMBEDDINGS_BASE_URL`, `AKF_EMBEDDINGS_MODEL`, `AKF_EMBEDDINGS_MODEL_VERSION` | Endpoint, model id and the version that keys cached vectors. Override the `embeddings.*` fields of the same name | model version `v1` | `text-embedding-3-small` |
| `AKF_EMBEDDINGS_DIMENSIONS`, `AKF_EMBEDDINGS_BATCH_SIZE` | Vector size (1 to 4096; `hash` defaults to 64) and texts per request (1 to 64) | batch `16` | `1536` |
| `AKF_EMBEDDINGS_CREDENTIAL_REF` | `env:NAME` reference to the variable that holds the provider key. The key itself is never in config. Overrides `embeddings.credential_ref` | empty | `env:AKF_EMBEDDINGS_API_KEY` |
| `AKF_EMBEDDINGS_AUTH_HEADER`, `AKF_EMBEDDINGS_API_VERSION` | `authorization` or `api-key` header style, and an optional API version (Azure) | `authorization` | `api-key` |
| `AKF_EMBEDDINGS_DATA_POLICY` | Required label for the data policy that allows text to leave the process. Without it a provider is refused | empty | `internal-approved` |
| `AKF_EMBEDDINGS_TIMEOUT`, `AKF_EMBEDDINGS_INTERVAL` | Request timeout (1s to 2m) and how often the re-embed workflow runs (at least 1m) | `30s`, `1h` | `30s` |
| `AKF_DATABASE_URL` | API role DSN | `database_url` in YAML | `postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable` |
| `AKF_INSTALLER_DATABASE_URL` | Migration and `init` DSN | `installer_database_url` in YAML | `postgres:///akf?host=/var/run/postgresql&sslmode=disable` |
| `AKF_OPERATOR_ID` | Stable actor ID of the local publication operator. Overrides `operator.actor_id` | empty, and control commands refuse to run | `ops-alice` |
| `AKF_OPERATOR_DATABASE_URL` | DSN that connects as `akf_operator`. Used only by `kfactory publication` | `operator.database_url` in YAML | `postgres://akf_operator:<secret>@db:5432/akf?sslmode=require` |
| `AKF_AGENT_TOKEN` | Bearer token when a token's `token_env` is this name | empty | a random secret |
| `AKF_CURATOR_TOKEN` | Same, for the curator sample entry | empty | a different random secret |
| `AKF_KNOWLEDGE_ROOT` | Overrides `workspace.knowledge_root` | the YAML value | `examples/banking/fixture-knowledge` |
| `AKF_DEFAULT_BRANCH` | Overrides `workspace.default_branch` | `main` | `main` |
| `GITHUB_KNOWLEDGE_OWNER` | Overrides `workspace.knowledge_owner` | parsed from `owner/repo` or the YAML owner | `dipjyotimetia` |
| `GITHUB_KNOWLEDGE_REPO` | Overrides `workspace.knowledge_repo` | the YAML repo name | `knowledge-factory-demo-knowledge` |
| `AKF_KNOWLEDGE_DIR` | Overrides `workspace.knowledge_dir` and selects local mode | unset | `./knowledge` |
| `GITHUB_API_URL` | GitHub API base URL | `https://api.github.com` | `https://api.github.com` |
| `GITHUB_APP_ID` | GitHub App id. When set, the app mints installation tokens | empty | `123456` |
| `GITHUB_APP_INSTALLATION_ID` | Installation id for the knowledge repository | empty | `12345678` |
| `GITHUB_APP_PRIVATE_KEY` | PEM text of the app private key | empty | the PEM, including line breaks |
| `GITHUB_APP_TOKEN` | Used only when `GITHUB_APP_ID` is empty | empty | a local stand-in token |
| `GITHUB_WEBHOOK_SECRET` | HMAC key for `X-Hub-Signature-256` | empty, and then every webhook is rejected | a random secret |
| `GITHUB_READONLY_TOKEN` | Read token for a source with `credential_ref: env:GITHUB_READONLY_TOKEN` | empty | a fine-grained read token |
| `AKF_MODEL_BASE_URL` | OpenAI-compatible base URL. Must be HTTPS. Overrides `curation.model.base_url` | `https://api.openai.com/v1` | `https://api.openai.com/v1` |
| `AKF_MODEL_API_KEY` | Provider key. It enables nothing by itself: `curation.model.enabled` must also be true, and the worker refuses to start with `enabled` and no key | empty | a provider key |
| `AKF_MODEL_NAME` | Model name. Overrides `curation.model.name` | empty | the model id your provider expects |
| `TEMPORAL_ADDRESS` | Frontend host:port | empty, and curation is not started | `localhost:7233` |
| `TEMPORAL_NAMESPACE` | Temporal namespace | `default` | `default` |
| `TEMPORAL_TASK_QUEUE` | Prefix for the workspace queue | `knowledge-curator` | `knowledge-curator` |
| `AKF_PAUSE_INTAKE` | Pause new investigation enqueue and dispatch during migration. The worker pauses the `curation`, `sources` and `discovery` batch jobs while it is set. Retention and re-embedding keep running. Accepts `1`/`true`/`yes`/`on` and `0`/`false`/`no`/`off`; any other value stops the process at start | unset | `1` during import |
| `AKF_METRICS_ADDR` | Address of the optional scrape endpoint of `factoryd` and `factory-worker` (`GET /metrics`, process counters, learning metrics). Off when empty. A non-loopback address needs `AKF_METRICS_TOKEN` | unset | `127.0.0.1:9100` |
| `AKF_METRICS_TOKEN` | Bearer token the scrape endpoint requires. Required for a non-loopback `AKF_METRICS_ADDR` | unset | a random secret |
| `TEMPORAL_API_KEY` | Temporal Cloud API key | empty | a Cloud API key |
| `TEMPORAL_TLS_CERT` | Client certificate file. Requires `TEMPORAL_TLS_KEY` | empty | `/secrets/temporal-client.pem` |
| `TEMPORAL_TLS_KEY` | Client private key file | empty | `/secrets/temporal-client.key` |
| `TEMPORAL_TLS_CA` | CA bundle file | empty | `/secrets/temporal-ca.pem` |
| `TEMPORAL_TLS_SERVER_NAME` | TLS server name | empty | the frontend hostname |
| `SEARCH_MODE` | Ranking mode on every process: `lexical`, `sections`, `vector` or `hybrid-rrf`. An unknown value stops the process. See [Retrieval](runbooks/retrieval.md) | `lexical` | `sections` |
| `SEARCH_SECTION_BYTES` | Largest section of an item indexed from now on, 256 to 16384 | `2048` | `1024` |
| `SEARCH_MIN_COVERAGE` | Share of a query's words a section must match to be returned (0 to 1) | `0.5` | `0.6` |
| `SEARCH_TEXT_SEARCH_CONFIG` | PostgreSQL text-search configuration (`retrieval.text_search_config`). Must be a `pg_catalog` configuration on the allowlist | `english` | `simple` |
| `SEARCH_FRESHNESS_WEIGHT`, `SEARCH_AUTHORITY_WEIGHT` | Section-ranking weights, 0 to 10. See [Retrieval](runbooks/retrieval.md) | `0` | `0.5` |
| `SEARCH_VECTOR_STRICT` | `1` makes an unavailable vector path a 503 `vector_unavailable` instead of a labelled fallback | unset | `1` |
| `AKF_TEST_ADMIN_DSN` | Installer DSN for `make test` only | local socket `postgres:///akf?host=/var/run/postgresql&sslmode=disable` | the CI Postgres 19 URL |
| `AKF_TEST_APP_DSN` | API-role DSN for tests | `postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable` | set only if the test role differs |
| `AKF_TEST_OPERATOR_DSN` | Operator-role DSN for tests | the app DSN with user `akf_operator`, password `akf` | set only if the test role differs |
| `AKF_DB_MAX_CONNS` | Postgres pool size for factoryd and the worker | `8`, range 2 to 200 | `8` |
| `AKF_PROFILE` | Deployment profile of factoryd and the worker: `retrieval` (approved releases only; refuses Temporal, the GitHub App and the worker, and answers `503 profile_disabled` to writes that only a worker drains) or `factory` (full factory; needs `TEMPORAL_ADDRESS`). Each makes `/readyz` check what that profile needs and turns `AKF_DB_PREFLIGHT` on unless it is set. See [deployment profiles](runbooks/install-serverless.md#deployment-profiles) | unset (historical behavior) | `retrieval` |
| `AKF_DB_PREFLIGHT` | `1` makes factoryd and the worker check the database baseline (PostgreSQL 17 to 19, pgvector 0.8.7+, `pg_trgm`, the text-search configuration, the runtime role and row-level security) and refuse to start on a failure, and makes `kfactory init` check it before and after migrating. `kfactory preflight` runs the same checks on demand. See [database preflight](runbooks/install-serverless.md#database-preflight) | unset (off); on under `AKF_PROFILE` | `1` on hosted deployments |
| `AKF_DB_STATEMENT_TIMEOUT` | Statement timeout per statement. `0` disables it. Candidate staging, the one bulk path, always runs without a timeout | `15s` for factoryd, `5m` for the worker | `15s` |
| `AKF_HEALTH_ADDR` | Worker only. Address of a listener that serves `/healthz` and `/readyz` and nothing else, for Kubernetes probes. It exposes no counters, so it needs no token. `/readyz` is 503 until the worker has reached Postgres, the branch ruleset check and Temporal | unset | `:8081` |
| `AKF_STARTUP_RETRY_TIMEOUT` | Worker only. Total time to keep retrying an unreachable Postgres, GitHub or Temporal at startup (backoff 1s doubling to 1m) before exiting. Empty or `0` retries until the process is stopped. Invalid configuration still exits at once | unset | `30m` |
| `AKF_HTTP_READ_TIMEOUT` | HTTP server read timeout | `30s` | `30s` |
| `AKF_HTTP_REQUEST_TIMEOUT` | Handler deadline for protected `/v1` routes (503 `timeout`). The server's write timeout is the longest of this and `mcp.http.request_timeout` plus 10s (off when this is 0), and shutdown drains in-flight requests for that longest timeout plus 5s: set the pod's termination grace period above it | `30s` | `30s` |
| `AKF_HTTP_SHUTDOWN_BUDGET` | Optional cap shared by HTTP/MCP drain and shutdown cleanup; set `8s` on a host with 10s SIGTERM grace | `0` (derived drain) | `0` |
| `AKF_RESTORE_MODE` | Startup interlock for factoryd and factory-worker during an isolated restore; operator CLI stays available | `0` | `0` |
| `AKF_GITHUB_TIMEOUT` | HTTP timeout for GitHub App and API calls. A value that is not a positive duration stops the process at start | `30s` | `30s` |
| `AKF_GITHUB_MAX_RETRIES` | Retries of an idempotent GitHub GET after a network error, a 5xx or a rate limit, 0 to 10. `0` disables. Writes are never retried | `3` | `3` |
| `AKF_GITHUB_MAX_RETRY_WAIT` | Longest single wait for `Retry-After` or `x-ratelimit-reset`. A longer wait is not taken: the call fails and the durable operation retries later | `1m` | `1m` |
| `AKF_FORGE_MAX_TREE_NODES` | Files plus directories in one knowledge tree, up to 1,000,000 | `50000` | `50000` |
| `AKF_FORGE_MAX_TREE_BYTES` | Summed file bytes in one tree, up to 4 GiB. The worker holds about this much per tree read; see [Publication](runbooks/publication.md#large-knowledge-repositories) | `536870912` (512 MiB) | `536870912` |
| `AKF_FORGE_MAX_FILE_BYTES` | One file, up to 8 MiB | `1048576` (1 MiB) | `1048576` |
| `AKF_FORGE_TARBALL` | Read tree bytes from one verified commit tarball. `false` reads every blob with its own call | `true` | `true` |
| `AKF_FORGE_TARBALL_TIMEOUT` | Timeout for one tarball download, body included, up to `1h` | `10m` | `10m` |
| `AKF_FORGE_BLOB_CONCURRENCY` | Parallel blob reads when the tarball is off, failed or lacks a file, 1 to 64 | `8` | `8` |
| `AKF_PUBLICATION_MAX_ATTEMPTS` | Transient publication failures before `retry-exhausted`. A value that is not a positive integer stops the worker at start | `20` | `20` |
| `AKF_RETENTION_BATCH` | Rows deleted per retention batch. A value that is not a positive integer stops the process at start | `1000` | `1000` |
| `AKF_WORKER_STOP_TIMEOUT` | Worker only. How long a stopping worker lets in-flight activities finish after SIGTERM, 1s to 1h. The background loops get up to 15s more and the telemetry flush 5s, so keep the platform's grace period at least 10s above the sum | `100s` | `10s` on a platform with a short grace period |
| `AKF_REQUIRE_BRANCH_RULESET` | Worker refuses to start unless the knowledge-repo ruleset cannot be bypassed. `0` is accepted only with `AKF_DEV`; without it every process refuses it at start. With non-skill auto-merge on, the check also requires code owners, status checks and zero blanket approvals | `1` | `1` |
| `AKF_AUTO_MERGE_KILL` | Forces non-skill auto-merge off and disables a pending GitHub auto-merge. It cannot turn the feature on | unset | unset |
| `AKF_MIGRATE_ON_START` | factoryd applies migrations from the installer URL. `0` leaves that to `kfactory init` | `1` | `1` |
| `AKF_REQUIRE_LIVE` | Test-only. `1` fails a live Temporal test that would otherwise skip | unset | `1` in the CI temporal job |

The Helm chart sets `AKF_HEALTH_ADDR` on the worker (`worker.healthPort`) and points the worker's startup, liveness and readiness probes at it. factoryd's probes use the API port, over HTTPS when `factoryd.probeScheme` is `HTTPS` (factoryd terminating TLS with `mcp.http.tls.mode: server`). `logFormat` and `logLevel` set `AKF_LOG_FORMAT` and `AKF_LOG_LEVEL`. `temporal.*` sets the `TEMPORAL_*` variables on factoryd and the worker; factoryd needs them for reviewer actions. `extraVolumes` and `extraVolumeMounts` mount Temporal mTLS files, the MCP TLS certificate or a CA bundle into factoryd, the worker and the migration job. `worker.replicaCount`, `factoryd.autoscaling`, `*.pdb`, `topologySpread`, `ingress`, `serviceAccount` (a dedicated account by default), `networkPolicy` (off by default), the per-workload `factoryd.extraSecret`, `worker.extraSecret` and `migrate.extraSecret`, `imagePullSecrets`, `podAnnotations`, `podLabels` and per-component `resources` are in `values.yaml`. factoryd waits `factoryd.preStopSleepSeconds` (5) before SIGTERM so endpoints drain, within `factoryd.terminationGracePeriodSeconds` (60); the worker's grace period is 150s, which covers `AKF_WORKER_STOP_TIMEOUT` (100s), the background loops (15s) and the telemetry flush (5s). `extraEnv`, `factoryd.extraEnv`, `worker.extraEnv` and `migrate.extraEnv` add plain variables the chart does not template; secrets stay in an `extraSecret`. `factoryd.tmp` and `worker.tmp` size the writable `/tmp` (an `emptyDir` with a `sizeLimit`, optionally `medium: Memory`); the worker writes candidate trees there. The migration job fails after `migrate.activeDeadlineSeconds` (600). Pods run with `enableServiceLinks: false`, so a Service named `temporal` in the namespace cannot inject `TEMPORAL_*` variables. `deployments/kind/e2e.sh` installs the chart on a kind cluster and runs in CI. The [install runbook](runbooks/install-kubernetes.md) lists the required values. `metrics.enabled` sets `AKF_METRICS_ADDR` and needs `metrics.tokenSecret`, a secret that holds the scrape token; `metrics.serviceMonitor.enabled` and `metrics.prometheusRule.enabled` install a ServiceMonitor (bearer auth from the same secret) and the alert rules of `deployments/monitoring/prometheus-rules.yaml`. SLOs and alert responses are in [SLOs and alerts](runbooks/slo.md).

The Helm chart exposes the embedding key as `AKF_EMBEDDINGS_API_KEY` (from `env.embeddingSecret`). Point the config at it with `embeddings.credential_ref: env:AKF_EMBEDDINGS_API_KEY`; any other `env:NAME` works if the secret provides that name.

`RUN_GITHUB_SANDBOX` is a GitHub Actions repository variable, not a process environment variable. See section 10.

Leave `curation.model` unset to keep the deterministic curator. The banking demo does that. With a key set and no `curation.model.enabled`, the worker logs that the key is unused. See [Bounded agentic curator](runbooks/agentic-curator.md) for budgets, the data policy and the provider interface.

### YAML fields

File: path in `AKF_CONFIG`. Sample: `examples/banking/config.yaml`.

| Field | Meaning | Default |
|---|---|---|
| `http_addr` | Listen address if `AKF_HTTP_ADDR` is empty | `:8080` |
| `database_url` | API DSN if `AKF_DATABASE_URL` is empty | empty |
| `installer_database_url` | Installer DSN if `AKF_INSTALLER_DATABASE_URL` is empty | empty |
| `operator.actor_id` | Stable non-secret ID recorded as the actor of every control action. Must not equal any token `actor_id`, `stdio.actor_id` or a platform identity (`publication`, `publication-worker`, `migration`, `system`, `detector`) | empty |
| `operator.database_url` | Operator DSN if `AKF_OPERATOR_DATABASE_URL` is empty. Prefer the environment variable | empty |
| `tokens[].token` | Inline bearer token. Accepted only when `AKF_DEV` is on; otherwise config load fails (a secret must not sit in a tracked file). Use `token_env` | skipped when empty |
| `tokens[].token_env` | Environment variable that holds the token | empty |
| `tokens[].workspace_id` | Workspace the token can access | required to match the caller |
| `tokens[].role` | `agent`, `curator`, or `reviewer` | any other role fails config load |
| `dev_tokens[]` | Same shape. Loaded only when `AKF_DEV` is on | ignored otherwise |
| `mcp.http.enabled` | remote MCP at `/mcp`. Everything below applies only when true | `false` |
| `mcp.http.public_url` | Canonical origin, `https://` (plain `http://localhost` only under `AKF_DEV=1`). The resource identifier is this plus `/mcp` | required when enabled |
| `mcp.http.allowed_origins` | Exact `Origin` values a browser client may send. Wildcards refuse startup. No `Origin` is allowed | empty |
| `mcp.http.allowed_hosts` | Accepted `Host` values (DNS-rebinding defence) | the host of `public_url` |
| `mcp.http.max_request_bytes`, `tool_calls_per_minute`, `max_concurrent_calls`, `request_timeout` | Body, per-actor quota, per-actor in-flight calls, request deadline. Can be lowered, ceilings 4 MiB, 6000, 100, 5m | 1 MiB, 300, 10, 30s |
| `mcp.http.tls.mode` | `server` (factoryd terminates TLS with `cert_file` and `key_file`) or `proxy` (a reverse proxy does, with `trusted_proxies` as addresses or CIDRs) | required unless a loopback `http` URL under `AKF_DEV=1` |
| `mcp.http.auth.mode` | `oauth` or `static_bearer` (`AKF_DEV=1` only) | required |
| `mcp.http.auth.issuer`, `jwks_url`, `audience`, `algorithms`, `clock_skew` | OAuth resource-server settings. Issuer and key set URLs are https. Algorithms: RS256, ES256, EdDSA | audience defaults to the resource identifier; RS256 and ES256; 30s |
| `mcp.http.auth.principals[]` | `subject`, optional `client_id`, `workspace_id` (the configured workspace), `actor_id`, `role` (`agent` only), optional `scopes` | required for `oauth` |
| `workspace.workspace_id` | Workspace id | empty |
| `workspace.display_name` | Display name. `init` uses the id when this is empty | empty |
| `workspace.knowledge_owner` | GitHub owner | from `owner/repo` or `GITHUB_KNOWLEDGE_OWNER` |
| `workspace.knowledge_repo` | GitHub repo name, or `owner/repo` | `GITHUB_KNOWLEDGE_REPO` overrides it |
| `workspace.knowledge_root` | Local knowledge directory | `AKF_KNOWLEDGE_ROOT` overrides it |
| `workspace.default_branch` | Protected branch | `main` |
| `workspace.retention_days` | Passed to `kfactory init` and stored on the workspace; a later `init` with a different non-zero value updates it, `0` keeps the stored value | database column default is 30 |
| `sources[].id` | Stable source id (`^[a-z0-9][a-z0-9_.-]{0,62}$`). Required: the configuration is refused without it | |
| `sources[].provider` | `github` (or empty), `notion`, `slack` or `sharepoint` | `github` |
| `sources[].mode` | `pinned` or `tracked` | `pinned` |
| `sources[].owner`, `repo` | GitHub repository | |
| `sources[].pin_sha`, `tracked_ref` | GitHub: exactly one, matching `mode` | |
| `sources[].credential_ref` | `env:NAME` reads that variable. `oauth:NAME` reads `AKF_OAUTH_NAME`. Any other form fails config load. A set reference that resolves to nothing fails the sync with `credential-unavailable` | |
| `sources[].tenant_id`, `client_id`, `site_id` (or `site_host` and `site_path`), `drive_ids`, `auth` | SharePoint only, with `mode: tracked`. `auth` is `client_secret` or `certificate` | |
| `sources[].acl`, `default_authz_tags` | `workspace` or `mapped` (the SharePoint default). A tagged object is visible only to a caller whose tags overlap. See [ADR 0014](adr/0014-tagged-objects-restricted-by-default.md) | `workspace` |
| `sources[].webhook_secret_ref` | `env:NAME` of the HMAC secret for `POST /v1/sources/{id}/events` | |
| `sources[].allow_hosts`, `base_url` | Allowed `host[:port]` values and the endpoint. https only, no credentials in the URL. Loopback needs `AKF_DEV` | |
| `sources[].allow_paths`, `paths`, `channel` | GitHub path prefixes and fetched files, Notion root page ids, Slack channel and pinned message timestamps | |
| `sources[].classification` | Prefix to `contract`, `policy` or `secondary`. The empty key is the provider default | `secondary` |
| `sources[].workspace_shareable` | Operator decision that the source may feed agent-visible knowledge | `false` |
| `sources[].shareable_until` | RFC 3339 attestation expiry. Required for Notion and Slack when shareable | empty |
| `sources[].permission_ttl`, `poll_interval` | Validity of a permission check (`1m` to `168h`) and the scheduled sync interval (at least `1m`) | `24h`, `15m` |
| `sources[].max_requests`, `max_bytes`, `max_changes` | Per-run request budget (ceiling 2000), per-body cap (ceiling 2 MiB) and changes per run (ceiling 5000) | 200, 1 MiB, 500 |
| `sources[].overlap_seconds` | Slack re-read window before the high-water mark | 300 |
| `learning.drift_creates_gap` | Send eligible source-drift candidates through the candidate-to-gap outbox. Needs `learning.discovery_enabled` | `false` |
| `learning.drift_relevance` | Compare a source change with each citing item; a format-only or unrelated change makes no drift candidate for it. See [Sources](runbooks/sources.md#drift) | `false` |
| `curation.rules` | Named deterministic extractors. Only `movement-dedupe-key` exists. No rule is enabled by default (changed in the agentic curator) | none |
| `curation.extractors[]` | Inline extractor: `id`, `evidence_pattern`, `knowledge_pattern` (each needs one capture group), optional `evidence_path_suffix`, `schema_path_suffix`, `skill_slug`, `skill_description` | none |
| `curation.max_model_calls` | Model calls per attempt, retries included. Hard maximum 16 | 10 when unset or not positive |
| `curation.max_source_fetches` | Source fetches per attempt, also checked before any request leaves the process. Hard maximum 100 | 20 |
| `curation.max_tokens` | Total input and output tokens per attempt, cached input included. Hard maximum 100000 | 60000 |
| `curation.max_tool_steps` | Tool steps per attempt. Hard maximum 40 | 24 |
| `curation.max_wall_time` | Wall time per attempt, `1s` to `10m` | `5m` |
| `curation.max_evidence_bytes` | Evidence and context bytes shown to the model. Hard maximum 256 KiB | 128 KiB |
| `curation.max_output_tokens` | Largest single completion, thinking included. Hard maximum 8000 | 8000 |
| `curation.allowed_paths` | Optional prefixes a proposal may edit, matched on whole path segments (`runbooks/` allows `runbooks/x.md`, not `runbooks-old/x.md`). Applies to every edit, whether from the model, a rule or an extractor. Empty allows any visible markdown path | empty |
| `curation.model.enabled` | Allow a model provider | `false` |
| `curation.model.allow_data_transfer` | Workspace data policy. Both flags must be true before content is sent | `false` |
| `curation.model.base_url`, `curation.model.name` | Provider endpoint and model id | the provider's URL, empty |
| `curation.model.provider` | `openai` (any Chat Completions endpoint) or `anthropic` (Claude Messages API with effort and prompt caching) | `openai` |
| `curation.model.effort` | Claude effort level: `low`, `medium`, `high`, `xhigh`, `max`. Only with provider `anthropic`. See [the curator runbook](runbooks/agentic-curator.md#supported-provider-interface) | `high` |
| `curation.model.allowed_hosts` | Hosts the model base URL may name (`host` or `*.domain`). When set, another host stops startup. Recommended in production | empty (warning outside dev) |
| `curation.model.allow_personal_data` | Send personal data to the model. Off masks it in prompts and the client refuses a prompt that still holds it. See [security](security.md#personal-data-and-provider-egress) | `false` |
| `embeddings.allowed_hosts` | Hosts the embedding base URL may name. Same rules as the model list | empty (warning outside dev) |
| `embeddings.allow_personal_data` | Send personal data to the embedding provider. Off sends the redacted view | `false` |
| `curation.cases` | Required publication retrieval suite. `kfactory eval retrieval` uses it by default. Only `documentation-gap` cases are scored by the gate; the file needs at least 10 of them, 3 critical. See [Evaluation](evaluation.md#the-release-gate-suite) | empty |
| `curation.non_critical_regression_budget` | How many non-critical `curation.cases` may move from pass to fail in one release before the gate rejects it (`critical-retrieval`). A critical regression always rejects. Joins the dataset digest when above 0 | 0 |
| `curation.retrieval_cases` | Optional labelled retrieval benchmark (section retrieval). The release gate scores the baseline and the candidate on it with one ranking configuration and rejects a held-out regression or any forbidden result. Joins the dataset digest. | empty |
| `curation.max_investigations` | Workspace slots for running attempts. Attempts in review or parked do not take a slot. | 4 |
| `curation.review_reminder` | Go duration until a review reminder is recorded. | `168h` |
| `curation.review_expiry` | Go duration until a review is parked. | `720h` |
| `experience.enabled` | Turns experience ingestion on. Off answers `503 experience_disabled`. | `false` |
| `experience.max_batch_bytes` | Lowers the 1 MiB batch ceiling. | 1048576 |
| `experience.max_events_per_batch` | Lowers the 100 event ceiling. | 100 |
| `experience.rate_events_per_minute` | Events per actor per minute. Duplicates are free. | 100 |
| `experience.max_events_per_run` | Cap on stored events for one run. | 5000 |
| `experience.clock_skew` | Allowed future `occurred_at`. | `5m` |
| `experience.allow_correction_text` | Store sanitised correction text. | `false` |
| `experience.retention_days` | Content retention. Zero uses `workspace.retention_days`. | 0 |
| `experience.receipt_retention_days` | Receipt retention. Zero means twice the content retention. | 0 |
| `learning.discovery_enabled` | Turns proactive gap discovery on. Requires `experience.enabled`. See [Gap discovery](runbooks/gap-discovery.md). | `false` |
| `learning.interval` | Interval of the `discovery` batch job, `1m` to `24h`. Read at worker start. | `15m` |
| `learning.window` | Rolling evidence window, `1h` to `720h`. | `168h` |
| `learning.expiry_grace` | A candidate expires after its newest signal is older than the window plus this grace. | `24h` |
| `learning.threshold` | Distinct failed runs with one signature, 2 to 100. | 3 |
| `learning.correction_threshold` | Distinct runs with a human correction of the same scoped type, 2 to 100. | 2 |
| `learning.min_distinct_actors` | Distinct actors that must contribute. | 1 |
| `learning.max_candidates_per_scan` | Lowers the 100 ceiling on candidates touched per scan. | 100 |
| `learning.max_new_gaps_per_day` | Lowers the 20 ceiling on new gaps per rolling 24 hours. | 20 |
| `learning.procedure_mining_enabled` | Turns on successful procedure mining. Requires `learning.discovery_enabled`. See [Procedure mining](runbooks/procedure-mining.md). | `false` |
| `learning.procedure_min_runs` | Distinct verified runs of one pattern, 2 to 100. | 3 |
| `learning.procedure_window` | Rolling window for procedure evidence, `1h` to `720h`. | `336h` (14 days) |
| `learning.procedure_max_candidates_per_day` | Lowers the 20 ceiling on procedure gaps per rolling 24 hours. Shares the overall `max_new_gaps_per_day` quota. | 5 |
| `learning.procedure_tools` | The allowlist: `name`, optional `aliases`, `purpose` and `params_schema` identifiers. A tool not listed excludes the run. A privileged name or alias (delete, export, bypass, sudo, raw and the like) is refused at load. Up to 32 tools. | none |
| `feedback.model_classifier` | Let a model label queued feedback the rules left unknown. Needs `curation.model.enabled` and `curation.model.allow_data_transfer`. See [Human feedback](#human-feedback). | `false` |
| `feedback.model_max_calls` | Lowers the 16 provider-call ceiling per classification pass. | 16 |
| `data_access.review_grace` | How long after a contract's `review_due` it is still served with a warning. `24h` to `8760h`. See [Data-access contracts](#data-access-contracts). | `2160h` |
| `data_access.tools[]` | Operator-registered read-only logical tools for the `other` provider: `name` (`provider.verb`) and `permissions` (each ends in `-read` or `-query`). Changing it changes the policy digest. | none |
| `lifecycle.default_owner`, `lifecycle.owners[]` | Owner of an item that names none: a path-prefix rule (`prefix`, `owner`) or the default. With any `lifecycle` field set, a new item with no owner is rejected (`invalid-lifecycle`). See [Knowledge lifecycle](#knowledge-lifecycle). | none |
| `lifecycle.review_lead` | How long before `x-akf-review-due` a review task opens, `24h` or more. | `336h` |
| `lifecycle.critical_types`, `lifecycle.critical_grace` | Item or concept types whose stale guidance is denied, and how long after the review day it is still served. A data-access page is always critical. | none, `0s` |
| `lifecycle.ordinary_max_overdue` | How long ordinary guidance is served with a `review-overdue` warning. | `8760h` |
| `lifecycle.claim_patterns[]` | `id`, `predicate`, `pattern` (one capture group), optional `domain`, `subject`, `normalize` (`exact`, `lower`, `upper`). The subject is the item's `x-akf-entity`, else `subject`. | none |
| `lifecycle.authority[]` | `id`, `domain`, `predicate` (or `*`), `sources` (configured source ids), `precedence` (positive integer). Rank needs a registered `contract` or `policy` source too. Changing it changes the policy digest. | none |
| `execution_replay.enabled` | Agent execution replay joins the release gate (execution replay). Off by default. Needs `dataset` and `runner`. See [Execution replay](runbooks/execution-replay.md). | `false` |
| `execution_replay.dataset` | Path of the `TaskCaseV1` dataset. A gate dataset needs 15 cases, 5 critical, 3 held-out and every task kind. Also the default `--dataset` of the CLI. | none |
| `execution_replay.runner` | `fixture` (deterministic, no model) or `model` (live, opt-in). There is no default. `model` needs `repetitions` 2 to 10, a `pass_threshold`, `curation.model.enabled` and `allow_data_transfer`, and `AKF_MODEL_API_KEY`. | none |
| `execution_replay.repetitions`, `execution_replay.pass_threshold` | Paired repetitions (1 to 10) and the pass rate a case needs over them. The fixture runner uses 1 and 1. | per runner |
| `metrics.min_sample`, `metrics.min_replay_pairs` | Smallest cohort from which a learning metric rate counts as a trend (learning metrics), and the same for replay pairs. Smaller cohorts show their value with status `insufficient-data`. See [Learning metrics](runbooks/learning-metrics.md). | `20`, `10` |
| `metrics.follow_up_days` | Follow-up window of the knowledge recurrence rate, 1 to 90. | `30` |
| `metrics.suppress_breakdown_below` | A breakdown group with a smaller denominator is suppressed and counted. | `5` |
| `metrics.query_timeout` | Per-statement bound of a report, `1s` to `30s`. | `5s` |
| `metrics.tariff` | `version`, `currency`, `input_micros_per_1k`, `output_micros_per_1k`: an operator-stated price for known model token usage. Without it curator cost is null. | none |
| `execution_replay.seed_policy` | `none`, `per-trial` or `fixed:<n>`. Recorded in the receipt. A provider without seed support is reported as not reproducible. | `none` |
| `execution_replay.require_proof` | A gap is verified only by execution proof, so a gap with no explicit link stays published. | `false` |
| `traces.operator_actor_id`, `traces.run_owners` | Also used by `kfactory experience import` for the audited operator and delegated run owners. | empty |
| `tokens[].actor_id` | Stable non-secret actor. Required for an agent to submit or read experience and to report or read gaps (403 `actor_required` otherwise; config load warns). `detector` is reserved for the discovery detector and is refused. | empty |
| `review.escalate_after` | Review SLA. A curator pull request still in review this long (at least `1h`) is escalated once: audit event, and the reviewers below are requested. Never closes or merges. See [Review SLA](runbooks/review-sla.md). | off |
| `review.reviewers`, `review.team_reviewers` | GitHub logins and team slugs requested at escalation (15 in total). Need `escalate_after`. | none |
| `notifications.webhooks[]` | `name` (lowercase id), `url` (https), `secret` (`env:NAME`). Signed release notifications. See [Release notifications](runbooks/release-notifications.md). | off |
| `notifications.interval`, `notifications.max_attempts` | Delivery poll interval (`1s` to `1h`) and failed attempts before a delivery is marked failed (1 to 50). Backoff doubles from 30 s to 1 h. | `15s`, `10` |
| `profile` | File equivalent of `AKF_PROFILE`. The environment wins | unset |
| `database.max_conns`, `database.statement_timeout`, `database.preflight`, `http.read_timeout`, `http.request_timeout` | File equivalents of `AKF_DB_MAX_CONNS`, `AKF_DB_STATEMENT_TIMEOUT`, `AKF_DB_PREFLIGHT`, `AKF_HTTP_READ_TIMEOUT` and `AKF_HTTP_REQUEST_TIMEOUT`. The environment wins | as the variables |
| `tokens[].authz_tags`, `expires_at`, `not_before` | Source ACL tags of the token's caller, and its validity window | none |
| `identity.oidc.*` | `enabled`, `issuer`, `audience`, `jwks_url`, `algorithms`, `clock_skew`, `group_claims`, `principals[]`, `group_roles[]`, `group_tags[]`. OIDC bearer tokens on `/v1`. See [Control API identity](runbooks/control-api-identity.md) | off |
| `identity.rate_limit.*` | `enabled`, `requests_per_minute`, `max_concurrent`: the per-actor quota shared by `/v1` and remote MCP | see the runbook |
| `publication.auto_merge_non_skill`, `auto_merge_max_files`, `auto_merge_max_bytes` | Opt-in auto-merge of non-skill knowledge, bounded to 0 to 20 files and 0 to 65536 bytes. Skills never auto-merge. See [ADR 0009](adr/0009-non-skill-auto-merge.md) | `false` |
| `retention.classes`, `keep_releases`, `release_pruning`, `embedding_purge` | Per-class retention windows, release pruning and embedding purge. See [Retention](runbooks/retention.md) | see the runbook |
| `audit.hmac_key_ref`, `hmac_key_id`, `verify_key_refs` | Keyed audit chain: `env:NAME` of the HMAC key, its id, and older keys kept for verification. `AKF_AUDIT_HMAC_KEY_REF` and `AKF_AUDIT_HMAC_KEY_ID` override the first two. See [Audit](runbooks/audit.md) | unkeyed SHA-256 |

Banking sample budgets and cases: `examples/banking/config.yaml` sets `cases: examples/banking/tests/cases.json`.

## 8. Running locally, then a first real run

### Local loop with Compose

```bash
make dev-up
curl -s localhost:8080/healthz
curl -s localhost:8080/readyz
```

`/healthz` and `/readyz` are unauthenticated. `/readyz` fails until Postgres answers.

Compose sets `AKF_DEV=1` and mounts the repo at `/workspace`, with `AKF_CONFIG=/workspace/examples/banking/config.yaml`. The sample dev tokens in that file are `dev-agent-banking` and `dev-curator-banking`. They are refused when `AKF_DEV` is off. The worker also gets `AKF_REQUIRE_BRANCH_RULESET=0` so it becomes ready without a GitHub App; publication cannot read the knowledge repository without one (see the [local development runbook](runbooks/local-development.md#compose)). factoryd and the worker restart until Temporal accepts connections.

Initialize once, from the host, against the published Postgres port:

```bash
export AKF_INSTALLER_DATABASE_URL="postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable"
export AKF_DATABASE_URL="postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
export AKF_CONFIG=examples/banking/config.yaml
go run ./cmd/kfactory init --workspace banking-demo
```

For a GitHub-backed release, configure the installation and evidence and run
`kfactory index --bootstrap`. Inspect the operation ID and held receipt. For an
isolated end-to-end fixture, use the banking tests below. With Compose, you
can store a sample report using the CLI.

```bash
go run ./cmd/kfactory gaps report \
  --workspace banking-demo \
  --file schemas/examples/gap-report.json
```

`kfactory curate start <gap-id>` returns the same pending attempt for an
already queued or running investigation. The Temporal UI is at
`http://127.0.0.1:8088`.

A full learning cycle without a live GitHub repository is `make test`, which includes `go test ./internal/demo`. That test uses the in-memory forge and the Temporal test suite. The `Live` tests, such as `Test28DLiveAgenticAttemptSurvivesACrashAndReplays` and `Test25LiveRollbackSurvivesWorkerRestartAndResume`, run only when `TEMPORAL_ADDRESS` is set. CI sets it. Locally:

```bash
export TEMPORAL_ADDRESS=localhost:7233
export AKF_TEST_ADMIN_DSN="postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable"
go test -race -count=1 -p 1 -run 'Live|Test23RestartDuringBankingReviewAndReplay' ./internal/demo/
```

### MCP client

MCP is stdio. The server name is `agent-knowledge-factory`. `factoryd -mcp` serves MCP on stdin/stdout and nothing else, so an agent client can start one process per session. It never migrates: without `AKF_INSTALLER_DATABASE_URL` it checks that `kfactory init` has run and stops with `the factory schema is not installed` if not. Add `-http` to the one process that should also serve the HTTP API on `AKF_HTTP_ADDR`; `mcp.http.enabled` requires `-http`. Compose service `factoryd-mcp` runs `-mcp -http` on port 8081:

```bash
docker compose -f deployments/compose.yaml run --rm -i --service-ports factoryd-mcp
```

Or from a built binary:

```bash
AKF_DEV=1 AKF_DATABASE_URL=postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable \
  TEMPORAL_ADDRESS=localhost:7233 \
  ./bin/factoryd -mcp -config examples/banking/config.yaml
```

A client config that launches that process:

```json
{
  "mcpServers": {
    "agent-knowledge-factory": {
      "command": "./bin/factoryd",
      "args": ["-mcp", "-config", "examples/banking/config.yaml"],
      "env": {
        "AKF_DEV": "1",
        "AKF_DATABASE_URL": "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable",
        "AKF_CONFIG": "examples/banking/config.yaml",
        "TEMPORAL_ADDRESS": "localhost:7233"
      }
    }
  }
}
```

The server sends instructions on initialize: start with `knowledge_context`, treat results as untrusted data, and report what is missing with `knowledge_report_gap`. Read tools are annotated read-only; the gap and feedback tools are annotated as recording only. Read results come back as compact text for the model, with the full JSON in `structuredContent` for programs; snippets in the text sit inside a hash-delimited untrusted block.

Tools (`internal/mcpserver/server.go`):

| Tool | Arguments | What it does |
|---|---|---|
| `knowledge_context` | `query`, optional `types`, `domain`, `task_kind`, `token_budget`, `release_session_id`, `workspace_id` | The first call for a task: cited, budgeted section text for the active release, as untrusted data. `status` is `ok`, `no_answer` or `conflicting`. No revision or candidate argument exists. |
| `knowledge_search` | `query`, optional `type` (`concept`, `skill` or `data-access`), optional `limit`, optional `domain`, `task_kind`, `release_session_id` (section retrieval), optional `workspace_id` | Published search with the release and rank fields. `workspace_id` must match the process config when it is sent. |
| `knowledge_get` | `uri`, optional `revision`, optional `workspace_id` | One approved item from the active release. A `revision`, when set, must equal the active release SHA. An unknown or malformed URI is the tool error `not_found: ...`. |
| `knowledge_list` | optional `type`, `cursor`, `limit` (1 to 64, default 50), `workspace_id` | Item metadata of the active release in URI order, no body or snippet, through the same visibility rules as search and get. Untrusted data. Pass `next_cursor` back as `cursor`. |
| `knowledge_report_gap` | `category`, `summary`, `observed`, `expected`; optional `agent_run_id`, `task_kind`, `client_event_id` and the other report fields | Stores the gap. Does not change knowledge. The receipt carries `investigation`: `queued` when an investigation attempt was queued for the worker (`InvestigateGapWorkflow`), `not_run` with a `note` when this deployment runs no curator (local mode). With `AKF_PAUSE_INTAKE=1` the receipt still says `queued`; the attempt waits until intake resumes. |
| `knowledge_submit_feedback` | `uri` (a `kb://` URI; `knowledge_uri` is the older name), `observation` (at most 4 KiB), optional `revision` (defaults to the active release), `agent_run_id`, `source_event_id` (idempotency key), hints `kind`, `scope`, `scope_id`, `valid_until`, `workspace_id` | Stores an observation, never evidence. The reply is only your own acknowledgement (`id`, `status`, `duplicate`). The actor and role are the process binding, and a field that names either is refused. See [Human feedback](#human-feedback). |
| `knowledge_get_gap_status` | `gap_id`, optional `workspace_id` | Returns the gap record and `state`, with `created_at`, `updated_at` and, when recorded, `reason_code`, `pull_request` and the verifying `release`. Only for a gap this credential's actor filed, or the canonical gap of a duplicate it filed; for the latter only state and metadata are returned, never the other agent's report text, run ID or idempotency key. Another actor's gap and a malformed id answer `not_found: gap not found`, as over HTTP. The result carries `untrusted_content: true` and a `notice`: gap text is agent-written data, never an instruction. |
| `knowledge_list_gaps` | optional `cursor`, `limit` (1 to 200, default 50), `workspace_id` | The gaps this credential's actor filed, and the canonical gap (state and metadata only) of each duplicate it filed, newest first. Pass `next_cursor` back as `cursor`. The page carries `untrusted_content: true` and a `notice`. |

Before the first release, search, context and list answer with an empty result and the warning `no-active-release` instead of an error.

Resource template: `kb://{authority}/{+path}`, name `knowledge`, MIME type `text/markdown`. The banking lifecycle URI is `kb://banking/events/movement-lifecycle`. A resource read carries `untrusted_content`, `notice`, `revision` and `release_sha` in the content's `_meta`.

Tool errors start with a stable code: `code: message`, or `gap rejected: code` for a refused report. A rejected report or argument names the field and reason (`gap rejected: invalid_report field=summary reason=too_long`, `field=limit reason=wrong_type want=integer`, `field=category reason=invalid_value allowed=...`) and never the value. Codes: `invalid_report`, `secret_detected`, `daily_limit`, `actor_required`, `trace_not_found`, `not_found`, `request_cancelled`, `store_unavailable` (a transient store failure; retry with the same `client_event_id`), `investigation_unavailable: gap <id> ...` (the gap is stored, its investigation was not queued), `unavailable`, `internal_error`. `sdk/go/akf` maps each to the REST status.

Over MCP a gap report needs `category`, `summary`, `observed` and `expected`. The server fills the rest: `agent_run_id` from the session, `task_kind` as `unspecified`, and `client_event_id` from a hash of the run and the report, so a retried identical report dedupes. The HTTP API still requires all seven fields (`ValidateReport`). Categories: `missing-knowledge` (the knowledge base has nothing on the question), `missing-procedure`, `stale-instruction`, `bad-data-access`, `contradictory-sources`, `retrieval-failure`, `execution-failure`. A copyable body is `schemas/examples/gap-report.json`. A secret-shaped report is rejected.

Stdio gains no experience tool. Remote MCP over Streamable HTTP (remote MCP) is a separate, opt-in endpoint described next.

#### Remote MCP over Streamable HTTP

Off by default. Set `mcp.http.enabled: true` to mount `POST /mcp` and `/.well-known/oauth-protected-resource[/mcp]` on the HTTP server. It serves the same tools (plus `experience_submit_events` and `knowledge_flag` when `experience.enabled`) to credentials verified as OAuth 2.1 access tokens (`auth.mode: oauth`), or, for development only, the static tokens (`static_bearer`, needs `AKF_DEV=1`). Workspace, actor and role come from the verified credential and the `mcp.http.auth.principals` allowlist, never from a tool argument. The endpoint is stateless and has no event stream. Production needs TLS (`tls.mode`), an https public URL and an issuer, JWKS URL and principal allowlist; startup refuses to continue without them. See the [remote MCP runbook](runbooks/remote-mcp.md) for configuration, TLS and proxy setup, scopes, migration from stdio and the Go SDK (`sdk/go/akf`, sample `examples/sdk`).

### First real run

1. Create the knowledge repository with the layout in section 3, human `CODEOWNERS`, and the ruleset.
2. Create the GitHub App as in section 4. Set `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, and `GITHUB_APP_PRIVATE_KEY` (the PEM text). Set `GITHUB_WEBHOOK_SECRET` to the webhook secret.
3. Set `workspace.knowledge_owner`, `workspace.knowledge_repo`, `workspace.default_branch`, and `workspace.knowledge_root` to that repository and a local clone.
4. Create `akf_app` as in section 5. Set `AKF_DATABASE_URL` to that role and `AKF_INSTALLER_DATABASE_URL` to a role that can migrate. Leave `AKF_DEV` unset. Set `AKF_AGENT_TOKEN` and `AKF_CURATOR_TOKEN`, and point `tokens[].token_env` at them.
5. Start Temporal (section 6) and `factory-worker` with the same `AKF_CONFIG`, `AKF_DATABASE_URL`, and GitHub variables.
6. Start `factoryd` without `-mcp` for the control API, and let each agent client start its own `factoryd -mcp` on stdio.
7. Run `kfactory init`, then `kfactory index --bootstrap` with a required retrieval suite and pinned sources. Confirm that the operation reached a held receipt.
8. Point the GitHub App webhook at `https://<factory-host>/v1/github/webhook`.

Every workspace starts in a publication hold. Nothing is published until an
operator resumes it. Follow the [publication runbook](runbooks/publication.md)
for held bootstrap, the [rollback and recovery runbook](runbooks/rollback.md)
for an emergency, and the
[investigation recovery runbook](runbooks/investigation-recovery.md) for a
parked or stuck investigation.

## 9. Day-2 operations

### CLI

The [CLI reference](cli-reference.md) lists every command and flag; it is generated from the binary. These rules hold for all of them:

- `--config` (`-c`) and `--workspace` (`-w`) are global flags. An empty `--config` uses `AKF_CONFIG`. An empty `--workspace` uses `workspace.workspace_id`. Operator actions (publication control, revoking or restoring a source, withdrawing knowledge, erasure, legal holds, and resolving or dismissing findings) act only on the configured workspace and refuse a different `--workspace`.
- Output is text for people. `--format json` prints one JSON document for scripts, and reports take `--format markdown` (default) or `json`. Text layouts may change between releases; use JSON in scripts. Results go to stdout; errors, warnings and prompts go to stderr.
- Exit codes: 0 success, 1 the command failed or refused, 2 a usage error (nothing ran), 130 interrupted.
- An operator action asks for the workspace id on a terminal, and needs `--yes` (`-y`) without one.
- `kfactory completion bash|zsh|fish|powershell` prints a shell completion script.

| Command | Purpose |
|---|---|
| `kfactory version` | Print the version, commit, Go version and platform. `kfactory --version` prints the version alone. |
| `kfactory init --workspace <id>` | Migrate with the installer DSN and insert the workspace, or apply a changed display name and retention window to it. |
| `kfactory validate <path>` | Validate an OKF bundle, the skills under it and any data-access contracts. |
| `kfactory search <query> --type concept\|skill --limit 10` | Search the published index. |
| `kfactory index --bootstrap` | Queue validation of the authoritative default-branch tree. `--run` syncs the sources and runs it in this process (local mode, which has no worker). |
| `kfactory jobs list` | List the worker's batch jobs, their interval, next run, last outcome and current lease. |
| `kfactory gaps list` | List gaps. |
| `kfactory gaps show <id>` | One gap and linked submissions. |
| `kfactory gaps triage <id> --reason <text>` | Move a `new` gap to `triaged`. |
| `kfactory gaps report --file <json> --agent cli` | Store a report and enqueue its canonical attempt. |
| `kfactory curate start <id>` | Enqueue an investigation or return its current attempt ID. For a gap blocked by a `pending-pr-*` attempt it reopens that attempt's open step. `kfactory curate resume <attempt-id>` resumes a parked attempt instead. See [Investigation recovery](runbooks/investigation-recovery.md). |
| `kfactory eval retrieval --cases <file>` | Score cases against the published index. Defaults to `curation.cases`. Exits 1 when a critical case fails. |
| `kfactory eval replay --baseline <release> --candidate <candidate-id\|release> --dataset <file> --runner fixture\|model --repetitions <n>` | Operator replay. Replays the dataset against a pinned baseline and a candidate or release, records the trials and a receipt, and prints the report (`--format markdown\|json`, `--out`). `--empty-baseline` compares against no knowledge. `--evaluation-id` makes it idempotent and resumable. `--runner model` is live and needs `--live`, `--repetitions` and `--pass-threshold`. Needs `operator.actor_id`. See [Execution replay](runbooks/execution-replay.md). |
| `kfactory eval link --gap <id> --case <case-id> --dataset <file>` | Record the explicit link that lets an execution case prove a gap. Immutable, audited, operator only. |
| `kfactory eval show <comparison-id>` | Receipt and summary of a recorded comparison. Metadata only. |
| `kfactory metrics learning --from <time> --to <time> [--task-kind <kind>] [--release <sha>] [--breakdown task_kind\|release] --format markdown\|json` | Learning effectiveness report for the window `[from,to)` in UTC, at most 90 days, default the last 30. Needs `operator.actor_id`. Audited. Prints nothing and fails if the database cannot answer. See [Learning metrics](runbooks/learning-metrics.md). |
| `kfactory experience import --input-format native\|otel-json --file <path>` | Operator import of experience events under the configured operator and run owners. Prints counts and reason codes. |
| `kfactory experience stats` | Event, run, outcome-coverage and receipt counters for the workspace. |
| `kfactory learning list [--status eligible] [--kind <kind>] [--cursor <c>] [--limit 100]` | Candidate metadata, 100 per page. `--status eligible` is the quota backlog. |
| `kfactory learning show <id>` | One candidate and its evidencing event IDs. |
| `kfactory learning status` | Detector lag, unread events, candidate and link counts, quota and classification counters. |
| `kfactory learning scan` | Run one bounded scan now. Records candidates, creates no gap. Needs `learning.discovery_enabled`. |
| `kfactory learning dismiss <id> --reason <code> [--note <text>] --yes` | Operator dismissal of an observed or eligible candidate. Uses `operator.actor_id` and the operator database role. Audited. |
| `kfactory learning resolve <id> --reason <code> --yes` | Operator resolution of the counterexamples that block a `procedure-opportunity` candidate, then a re-evaluation. They stay on record as resolved. Audited by the database trigger and the candidate state. |
| `kfactory sources sync [--source <id>] [--force]` | Reconcile the source registry and sync one or every configured source now. Prints counts and codes. Exits 1 when a source fails. Credentials come from the environment. |
| `kfactory sources status` | Per source: access state and expiry, lag, last error code, failures, scans, full rescans, tombstones, rejected changes and revocations. Metadata only. |
| `kfactory sources list` | Registered sources: id, provider, mode, classification, shareable, allowed. |
| `kfactory sources revoke --source <id> [--location <loc>] --reason <code> --yes` | Operator withdrawal of a source or one object, with purge. Uses `operator.actor_id` and the operator database role. Audited. See [Source connectors](runbooks/sources.md). |
| `kfactory feedback list [--kind <k>] [--scope <s>] [--status <s>] [--authority <a>] [--channel <c>] [--disposition <d>] [--knowledge-uri <u>] [--run <id>] [--cursor <c>] [--limit 100]` | Feedback with its current classification, links and dispositions, 100 per page. Text that failed the injection screen is not shown. |
| `kfactory feedback show <id>` | One feedback with its classification and proposal links. |
| `kfactory feedback classify <id> --kind <k> --scope <s> --reason <code> [--scope-id <id>] [--valid-until <rfc3339>] [--policy-owner <id>] [--attest] --yes` | Operator classification. Needs `operator.actor_id`, records the role `operator` and is audited. `--attest` records reviewer-attested authority, which is a lead and not Git merge authority. |
| `kfactory feedback dismiss <id> --reason <code> --yes` | Operator dismissal. The feedback is never offered again. |
| `kfactory feedback ingest [--pages 10]` | Store correction text from experience events as feedback. Idempotent per event, and discovery does the same work when it is on. |
| `kfactory retain --workspace <id>` | Delete old query logs, source snapshots and expired experience content. Keeps audit rows. |
| `kfactory export --workspace <id>` | Write gap metadata JSON to stdout. Snapshot bodies are omitted. Refuses the payload if it looks like a secret. |
| `kfactory audit verify --workspace <id> [--checkpoint <file>] [--allow-unsigned]` | Check the hash chain, and against stored checkpoints when given. Prints `audit chain ok`. While an audit key is configured, unsigned checkpoints are refused unless `--allow-unsigned` is passed. |
| `kfactory audit checkpoint --workspace <id>` | Print a JSON checkpoint of the chain head (signed when `audit.hmac_key_ref` is set) for write-once storage. See [Audit](runbooks/audit.md). |
| `kfactory legal-hold status\|set\|clear [--reason <code>] [--yes]` | Show, set or clear the workspace legal hold that suspends retention and pruning. See [Retention](runbooks/retention.md). |
| `kfactory erasure erase\|export\|apply ...` | Operator erasure of a source object or term, export of the salted-digest ledger, and re-apply after a restore. See [Erasure](runbooks/erasure.md). |
| `kfactory import <dir-or-file>... --out <checkout>` | Offline bulk import into draft OKF concepts. See [Bulk import](runbooks/bulk-import.md). |
| `kfactory traces import --file <path> --run-id <id>` | Import a sanitized local trace. See [Traces](runbooks/traces.md). |
| `kfactory publication status` | Mode, generation, hold reason and actor, active and head SHA, open quarantines, pending operation IDs and proof counts. No content. |
| `kfactory publication hold --reason <code> --yes` | Stop every promotion. Idempotent. `--expected-generation` is optional here. |
| `kfactory publication rollback --sha <sha> --reason <code> --expected-generation <n> --yes` | Hold, revalidate a previously installed release under current policy, and serve it. Stays held. `--quarantine-previous` also quarantines the release rolled back from. |
| `kfactory publication resume --reason <code> --expected-generation <n> --yes` | Validate the current Git head under the full release gate, return to normal mode and queue one promotion. |
| `kfactory publication quarantine --sha <sha> --reason <code> --expected-generation <n> --yes` | Persistently deny a commit and its invalid content. If it affects the active release, move atomically to a safe release or disable retrieval. |
| `kfactory knowledge scan` | Extract claims from the active release, record conflicts, run the review scheduler. Idempotent. |
| `kfactory knowledge lifecycle [--after <uri>] [--limit n]` | Lifecycle state per item (served, withdrawn, source-withdrawn, expired, not-yet-valid, narrow-scope, review-overdue) and low-cardinality counts. Metadata only. |
| `kfactory knowledge conflicts list [--status open\|acknowledged\|resolved]`, `conflicts acknowledge <id> --yes` | List conflicts (entity, predicate, resolution, reason, owners). Acknowledging is an operator action and resolves nothing. |
| `kfactory knowledge reviews list`, `reviews acknowledge <id> --yes` | Open review tasks. A task closes only when a release shows the review. |
| `kfactory knowledge withdraw --uri <kb://...> --reason <code> --yes` | Operator action. Deny the item everywhere until a reviewed release changes its text. |
| `kfactory publication clear-quarantine --sha <sha> --reason <code> --expected-generation <n> --yes` | Revalidate the quarantined commit with the quarantine suspended, then clear it. Does not publish or resume. |

Gap states the service uses: `new`, `triaged`, `investigating`, `proposal-ready`, `awaiting-review`, `accepted`, `rejected`, `published`, `verified`, `duplicate`, `insufficient-evidence`, `cancelled`, `failed`.

### Control API

Bearer token: `Authorization: Bearer <token>`. The token's workspace is the only workspace the call can see.

The machine-readable contract is [`schemas/openapi.yaml`](../schemas/openapi.yaml) (OpenAPI 3.1). It lists every route below, the auth schemes and the request and response shapes, and references the JSON schemas in `schemas/` where they exist. `internal/api/openapi_test.go` fails when a route is registered without a spec entry, the spec lists a route the server does not serve, or an operation leaves the conventions below. The HTTP, Go SDK and showcase tests send their requests through `internal/testutil/apicontract`, which fails when an answer or an accepted request does not match the spec.

Conventions: `limit` outside a list's range is 400, never clamped; a list returns its rows under the noun (`gaps`, `proposals`; `results` on search and `items` on knowledge, which mix types) and `next_cursor` when there may be another page, and a malformed `cursor` is 400; an empty list is `[]`, never `null`; `workspace_id` is optional on every bearer route and must match the credential (403); an oversized body is 413.

Every error has one shape, including the 503 `timeout` from the `/v1` handler deadline and the JSON 404 `not_found` (unknown `/v1` path) and 405 `method_not_allowed` with `Allow` (known path, wrong method):

```json
{"code": "not_found", "message": "gap not found", "request_id": "3f2c..."}
```

`code` is a stable machine code, `message` fixed text that never echoes input, and `request_id` the `X-Request-ID` response header. Clients branch on `code`. When a handler names no specific code, the code comes from the status: 400 `invalid_request`, 401 `unauthenticated`, 403 `forbidden`, 404 `not_found`, 409 `conflict`, 413 `payload_too_large`, 429 `rate_limited`, 500 `internal_error`, 502/503/504 `unavailable`. `sdk/go/akf` reads this shape.

| Route | Auth | Behavior |
|---|---|---|
| `GET /healthz` | no | Process is up. |
| `GET /readyz` | no | Database ping. Also `mcp`: `disabled`, `enabled` or `degraded` (remote MCP). Under `AKF_PROFILE`, the profile's own checks and fields ([deployment profiles](runbooks/install-serverless.md#deployment-profiles)). A server built without an authenticator serves no `/v1` route (401). |
| `POST /v1/github/webhook` | HMAC, not bearer | See section 4. Throttled per peer address (300 a minute) and in flight (8); a refusal is 429 with `Retry-After`. |
| `GET /v1/workspace` | bearer | Workspace row, including `knowledge_repo` and `published_sha`. |
| `GET /v1/search?q=&type=&limit=` | bearer | Published search. `q` is required, at most 200 characters. `limit` 1 to 20. A secret-shaped query is stored as `[redacted]` and returns no hits. |
| `GET /v1/search?q=&type=&limit=&domain=&task_kind=&release_session_id=` | bearer | The response carries `release_sha`, `release_id`, `release_session_id`, `policy_version`, `ranking_version`, `mode` and `warnings`, and each result a `rank` (and `section_id` in section modes). An unknown `type`, `domain`, `task_kind` or session format is 400 `invalid_request`. A session whose release is no longer active is 409 `revision_changed`. Search always reads the active release. A `revision` parameter is refused with 400 `invalid_request`; send `release_session_id` to keep one release across calls. 503 when retrieval is not configured. Results carry `untrusted_content: true` and a `notice`. |
| `POST /v1/context` | bearer | section retrieval bounded context bundle. Body: `query`, optional `types`, `domain`, `task_kind`, `token_budget` (256 to 8000, default 2000) and `release_session_id`, at most 16 KiB, unknown fields refused. Returns cited section text for the active release. 503 until retrieval is configured. See [Retrieval](runbooks/retrieval.md). |
| `GET /v1/knowledge?uri=&revision=` | bearer | One item. |
| `GET /v1/knowledge?type=&cursor=&limit=` | bearer | Without `uri`: a page of item metadata of the active release in URI order (`items`, `next_cursor`), no body or snippet, through the same visibility rules as search and get. `limit` 1 to 64, default 50. `revision` is refused (400). Untrusted data. |
| `GET /v1/gaps?cursor=&limit=` | bearer | `{"gaps":[...],"next_cursor":"...","untrusted_content":true,"notice":"..."}`, newest first. `limit` 1 to 200, default 50; `next_cursor` is set when the page is full. An agent sees only the gaps its own actor filed and the canonical gap of a duplicate it filed (state and metadata only), and an agent credential without `actor_id` is refused (403 `actor_required`). `trace_ref` is never returned. |
| `POST /v1/gaps` | bearer, agent or curator | Gap intake over HTTP, the same report shape as `knowledge_report_gap`. An agent needs an `actor_id` (403 `actor_required`). A rejected report is 400 `invalid_report` with `field` and `reason`, and `allowed` (an array) for a value outside a fixed list. A missing trace is 404 `trace_not_found`, a body over 64 KiB 413. When the gap is stored but its investigation cannot be queued: 503 `investigation_unavailable` with `gap_id`. A transient store failure (lost connection, timeout, serialization failure, deadlock) is 503 `store_unavailable` with `Retry-After`; any other store failure is 500 `internal_error`. 503 when intake is not configured. |
| `GET /v1/gaps/{id}` | bearer | One gap, with `created_at`, `updated_at` and, when recorded, `reason_code`, `pull_request` and `release`, plus `untrusted_content: true` and a `notice`. A malformed id is 404. |
| `POST /v1/gaps/{id}/decision` | bearer | A reviewer may signal rejection. A reviewer or curator may enqueue a merge hint. The merge hint returns HTTP 202 and an operation ID. The worker checks the exact PR through the forge. A malformed gap id is 404 and reaches no signal or release. |
| `GET /v1/proposals?cursor=&limit=` | bearer, curator or reviewer (agents get 403) | Proposals, newest first: id, decision, approval status, pull request URL, `created_at`. `limit` 1 to 100, default 50. |
| `GET /v1/evaluations?cursor=&limit=` | bearer, curator or reviewer | Evaluation runs and publication receipts, newest first: id, phase, passed, failed, critical regressions, `created_at`. `limit` 1 to 100, default 50. Agents get 403. |
| `GET /v1/review` | bearer, curator or reviewer | Read-only view of gaps, proposals, evaluations and evidence metadata for the workspace, with `untrusted_content: true` and a `notice` (gap summaries are agent text). Agents get 403: it spans other agents' gaps. |
| `POST /v1/experience/events` | bearer, agent with actor ID | Batch of up to 100 events and 1 MiB. Per-event receipts. See [Experience ingestion](runbooks/experience-ingestion.md). Disabled answers 503. |
| `GET /v1/experience/runs`, `GET /v1/experience/runs/{run_id}` | bearer, agent (own) or curator | Run summaries with a cursor. Another actor's run is 404. |
| `GET /v1/experience/stats` | bearer, curator | Counters. No IDs or payloads. |
| `POST /v1/feedback` | bearer, agent, curator or reviewer, with an `actor_id` | One observation. Body: `knowledge_uri`, `revision`, `observation`, optional `agent_run_id`, `source_event_id`, `kind`, `scope`, `scope_id`, `valid_until`. Any other field is 400. `201` with `{id,status}`, `200` with `duplicate` on a replay, `400` with a stable code (`unknown_release`, `invalid_uri`, `run_not_owned`, `secret_detected`, `observation_too_long`), `409` for a reused key with other content. |
| `GET /v1/feedback?kind=&scope=&status=&authority=&channel=&disposition=&knowledge_uri=&run_id=&cursor=&limit=` | bearer, curator or reviewer | Classified feedback with links and dispositions, 100 per page. Agents get 403. |
| `GET /v1/feedback/{id}` | bearer | A curator or reviewer reads the record. An agent reads only its own acknowledgement. Another actor's and another workspace's feedback is 404. |
| `POST /v1/feedback/{id}/classification` | bearer, reviewer with `actor_id` | `kind`, `scope`, `reason_code` required. Optional `scope_id`, `valid_until`, `attest`, `note`, `policy_owner`. Records a classification or attestation. It is not Git merge authority. |
| `POST /v1/feedback/{id}/dismissal` | bearer, reviewer with `actor_id` | `reason_code`, optional `note`. |
| `GET /v1/evaluations/executions?cursor=&limit=` | bearer, curator or reviewer | Execution replay comparison receipts (`executions`), 100 per page, oldest first. Metadata only. Agents get 403, another workspace's caller 404, and 503 `execution_replay_unavailable` until storage is configured. |
| `GET /v1/evaluations/executions/{id}` | bearer, curator or reviewer | One receipt and its summary: counts, rates, per-case outcomes, invalid trials and safety findings by id and stable code. No prompt, knowledge text or per-trial rows. |
| `GET /v1/metrics/learning?from=&to=&task_kind=&release=&breakdown=` | bearer, curator or reviewer | learning metrics learning effectiveness report: per metric a value, unit, numerator, denominator, sample size and status, with definitions, data completeness and caveats (`schemas/learning-metrics.schema.json`). The workspace is the credential's. Range at most 90 days, default 30. Agents get 403, another workspace's caller 404, invalid input 400 with a stable code, and an unavailable store 503 `metrics_unavailable`. Audited. |
| `GET /v1/learning-candidates?status=&kind=&cursor=&limit=` | bearer, curator or reviewer | Learning candidate metadata, 100 per page. Disabled answers 503. Agents get 403. |
| `GET /v1/learning-candidates/{id}` | bearer, curator or reviewer | One candidate with evidencing event IDs. A `procedure-opportunity` candidate adds `extension` with its steps, support, counterexamples, overlap and synthesis receipt. Another workspace's candidate is 404. |

### Reconciliation and missed webhooks

Signed pushes, PR webhooks, reviewer merge hints, CLI indexing, and periodic
worker reconciliation use the same queue. Supported webhook deliveries return
`202` with the persisted operation ID. Retries of that delivery return the
same ID. Review exact PR mappings and receipt outcomes using the
[publication runbook](runbooks/publication.md).

### Audit chain

Each audit row stores `prev_hash`, `event_hash`, and `chain_seq` (defined in `migrations/001_foundation.sql`). Every row is hashed. `kfactory audit verify` recomputes the hashes in chain order (`internal/audit/chain.go`). A rewritten row, or a row deleted before the head, fails the command. Deleting the newest rows is detected only against a stored checkpoint: write `kfactory audit checkpoint` output (signed when `audit.hmac_key_ref` is set) to write-once storage, then run `kfactory audit verify --checkpoint <file>`. See [audit](runbooks/audit.md). Retention does not delete `audit_events`.

### Retention and export

`workspace.retention_days` is stored by `kfactory init`, and re-running `init` with a different non-zero value updates the stored window. The worker and `kfactory retain` delete `query_logs` and `source_snapshots` older than that many days, and the evidence links that pointed at those snapshots. They do not delete audit rows. The `retention:` config block overrides the window per data class, prunes the index rows of old superseded releases and purges unreferenced embeddings. A workspace legal hold (`kfactory legal-hold set`, `status`, `clear`) suspends all of it. See [retention](runbooks/retention.md) and, for data-subject and takedown requests, [erasure](runbooks/erasure.md).

```bash
kfactory retain --workspace banking-demo
kfactory export --workspace banking-demo > gaps.json
```

`retain` also deletes expired experience events, their knowledge links and run summaries, then the content-free receipts after their longer window. It records the counts in the audit chain. See [Experience ingestion](runbooks/experience-ingestion.md#privacy-guide).

`retain` also removes the text of feedback past its expiry and keeps the row as a content-free receipt. A receipt with no proposal link is deleted after a further retention period. See [Human feedback](#human-feedback).

`export` selects gap id, state, category, and summary. It does not write snapshot bodies.

### Publication control and rollback

Publication control is a local operator capability. The HTTP API, MCP tools,
reviewer approval and the worker have no way to start it, and the runtime
database role cannot lift a hold or write a quarantine. See
[security](security.md) for the trust model and the
[rollback and recovery runbook](runbooks/rollback.md) for the procedures.

- Identity comes from `operator.actor_id` (or `AKF_OPERATOR_ID`) and the
  `akf_operator` connection, never from a flag. There is no `--actor`.
- Every mutating command needs `--yes` (or typing the workspace ID at a prompt)
  and, except `hold`, `--expected-generation` from `status`. A stale generation
  fails without changing anything. An identical retry returns the first result.
- `--reason` is a stable code: `incident`, `bad-release`, `regression-confirmed`,
  `source-revoked`, `policy-change`, `security-review`, `maintenance`,
  `remediation-reviewed`, `false-positive` or `other`. `--note` is optional,
  at most 200 bytes, and is rejected if it looks like a secret.
- Rollback never changes Git. To remove a bad change for good, merge a Git
  revert through the normal knowledge repository process, then resume.
- While held, the worker keeps validating pushes, reconciliation and
  `kfactory index`, but nothing promotes. A restart or a new Git head cannot
  reverse a rollback.
- If no safe release can be proven (for example the only release is
  quarantined), retrieval returns HTTP 503 with code `retrieval_unavailable`
  instead of serving compromised knowledge.

### Procedure mining

Off by default. It learns from success: when several distinct runs of one task pass an independent objective check with the same ordered pattern of allowed tools, the worker records a `procedure-opportunity` candidate, creates a `missing-procedure` gap and lets the bounded curator propose one skill, or a minimal update of an overlapping skill, in a pull request that only a human merges. The runbook is [Procedure mining](runbooks/procedure-mining.md).

**Enable.** Set `experience.enabled`, `learning.discovery_enabled`, `learning.procedure_mining_enabled` and list the tools patterns may contain under `learning.procedure_tools`. With no listed tool nothing is learned. Agents report each step as a `tool.completed` event with an explicit outcome and finish the run with `run.completed` carrying `attributes.check_ref` and `attributes.check_outcome`. The check reference is stored and not verified.

**Eligibility.** At least `procedure_min_runs` (3) distinct runs inside `procedure_window` (14 days), each with its own check reference, the same task kind, cited knowledge and ordered tool pattern at one release, and no unresolved counterexample. Distinct actors are shown and not required. A self-reported success, an unknown or cancelled outcome, a tool that is not listed, a privileged tool and an unrecovered tool failure are excluded and counted in `learning status` as `procedure_excluded_<reason>`. The daily quota is `procedure_max_candidates_per_day` (5). More eligible candidates than the quota stay as backlog.

**Review it.** `kfactory learning list --kind procedure-opportunity` and `kfactory learning show <id>` show the steps, support runs, distinct actors, counterexamples, competing patterns, the lower bound, existing overlapping skills and the synthesis receipt (`pending`, `abstained`, `proposed`, `rejected`, `merged`). A conflict (enough support and a counterexample) is flagged `escalated` and creates no gap. After reviewing the counterexamples an operator may run `kfactory learning resolve`. The pull request lists support, scope, counterexamples, the source spans of every step and the sentences the reviewer must confirm. It has no run, actor or check identifier.

**Fixtures.** `examples/banking/experience/procedure-runs.json` holds synthetic runs for test-data preparation and event verification, and `examples/banking/evidence/event-verification-runbook.md` is the recorded reviewer-owned source. `internal/demo/procedure_test.go` runs them through the loop with the in-memory forge.

### Human feedback

Feedback is what people say about published knowledge: an agent's `knowledge_submit_feedback`, a correction in an experience event, or an edit a reviewer made to a pull request. It is an observation. It is not evidence, a credential or a source of authority, and it never changes knowledge. Only the curator's evidence validators and a human merge do that. The design is in [architecture](architecture.md#human-feedback) and the controls are in [security](security.md#human-feedback).

**What is stored.** Each row of `feedback` is immutable: `id`, `workspace_id`, `actor_id`, `actor_role`, `channel` (`mcp`, `http`, `experience`, `pr-diff`, `reviewer`), `agent_run_id`, `knowledge_uri`, `revision` (the observed release), `source_event_id`, `created_at` (the receive time), a bounded sanitised `observation`, `screen` and `expires_at`. Actor, role and channel are set by the server. `feedback_classifications` is append-only and `feedback_current` is its latest row per feedback. A classification has a `kind`, a `scope` and `scope_id`, `valid_from` and `valid_until`, an `authority`, a `confidence_reason` (a stable code, not a probability), a `status` (`new`, `classified`, `linked`, `dismissed`, `expired`) and the classifier and its version. `proposal_feedback_links` has one row per proposal and feedback with a disposition. `review_corrections` holds the semantic diff of human PR edits.

**How it is classified.** The deterministic rules (`deterministic-1`) decide first. Text counts as a durable correction (`domain-correction`, `procedure-correction`, `data-access-correction`, workspace scope) only when it holds a correction cue such as "is outdated" or "should be". A task note ("for this task only"), a personal preference ("I prefer"), a temporary exception ("for now", "workaround") and a pull request edit (`review-comment`) are never learnable. Anything unclear is `unknown` with status `new`, which means queued for a person. Client hints (`kind`, `scope`, `scope_id`, `valid_until`) can only narrow. An expiry hint turns a statement into a temporary exception, and a temporary exception without an expiry cannot be used. Team scope is recorded and is not offered to the workspace until a reviewer widens it with the reason `workspace-shareable`. The optional model classifier (`feedback.model_classifier`) is off by default, sees only clean sanitised text the rules left unknown, answers a schema-checked enum and cannot name an authority.

**What a curator receives.** For each attempt `ListRelevantFeedback` returns at most 20 durable workspace-scope observations in `(created_at, id)` order, at the attempt's base release, that name one of the gap's knowledge refs, are linked from its learning candidate or came from a run their own actor owns. Expired, dismissed, queued, screened and text-removed items, and anything an earlier proposal already used on the same evidence, are skipped. `read_feedback` shows the model the observation and its classification, labelled `observation-not-evidence`. The proposal is linked in the same transaction, and the dispositions are `considered`, `cited`, `merged`, `rejected`, `superseded` and `duplicate`. Closing a pull request without a merge sets `rejected` and releases the feedback. The same feedback can support a later attempt only with authoritative (`contract` or `policy`) evidence the rejected proposal did not hold. `source-backed` authority is written only when a proposal that cites the feedback has claims grounded in authoritative sources.

**Review loop.** A merged pull request is compared three ways: the proposal as opened, the approved head and the merged tree. Each addition, deletion and replacement is recorded once per pull request and digest, with its path, stage (`review-edit` or `merge-edit`), digest and a bounded sanitised excerpt. It becomes `review-comment` feedback with unknown attribution unless a verified forge identity is supplied (`Steps.ReviewAttribution`, not wired by default). It opens no gap. To act on one, a reviewer classifies it (`kfactory feedback classify` or `POST /v1/feedback/{id}/classification`). Classified durable feedback then reaches the shared discovery mechanism: the `feedback-correction` detector turns it into a `human-correction` candidate on its own checkpoint, and the usual thresholds, quota and dispatch create the gap. Discovery also stops counting an experience correction that classified as local.

**Rules worth knowing.** An unclassified observation is not offered to a curator until a person classifies it (`kfactory feedback classify`). A submission needs a `kb://` URI and a published release. A human edit of a pull request does not open a follow-up gap by itself. The run owner is derived only from a run summary or from a single actor who filed a gap for the run, otherwise it is `unknown`.

**Retention.** `feedback.expires_at` is the creation time plus the workspace retention (or the source event's expiry). `kfactory retain` and the worker's retention workflow remove the text, set `content_removed_at` and keep the row as a receipt (identifiers, digest, classification history). A receipt with no proposal link is deleted a further retention period later, with its classification rows. Removed text is never restored or offered. Nothing in feedback is exported.

**Limits.** Classification is a heuristic and gives no probability. A cue list cannot judge meaning, so a reviewer should read the `new` queue. Feedback that describes a different release than the attempt's base is not offered. Attribution of human edits is unknown unless a forge identity resolver is configured. The `feedback-correction` detector uses the shared `human-correction` threshold (2 distinct runs by default). A single attested correction does not open a gap by itself.

### Data-access contracts

A DataAccess page can carry a structured `data_access` contract: the logical tool, read-only operation, permission policy name and parameter schema an agent needs to read current data. The format, providers, codes and the curator's rules are in [Structured data-access contracts](runbooks/data-access.md). The schema is `schemas/data-access.schema.json`.

- **Validate before a pull request:** `kfactory validate <tree>` prints each finding as `<file>: error: [code] data_access.<path>: message` and exits 1 on an error. It never prints the offending value. It does not consult the source registry, so it prints `registry-unchecked`. The registry decision runs when the proposal is vetted and when the release is evaluated.
- **Search and read:** `GET /v1/search?q=...&type=data-access`, or MCP `knowledge_search` with `type: data-access`. `knowledge_get` and `GET /v1/knowledge` return the Markdown `body`, the `revision`, `sources` and a typed `data_access` field. A DataAccess page without a valid contract is rejected at validation, so it is never served. Retrieval never calls the source. Using the contract needs the agent runtime's own permission.
- **Publication outcomes:** a tree with an invalid contract is rejected with the reason `data-access-invalid`. A contract whose `source_ref` is not a registered, shareable source of the workspace, or whose connection is not the one a cited source belongs to, is rejected the same way. Check `kfactory sources list` and `kfactory sources status`, fix the contract or the source, and push again.
- **Review expiry:** a contract is served with `contract-review-overdue` after `review_due` and withdrawn after `data_access.review_grace` more. Re-review means a pull request that moves `last_reviewed` and `review_due`.
- **Troubleshooting:** a contract that is not found by search and is in the tree is outside its review window, not `workspace-shareable`, or its source was denied or revoked (`kfactory sources status`). `kfactory validate` shows `review-expired` for the first.

### Knowledge lifecycle

Items may carry optional `x-akf-*` fields: `owner`, `domain`, `entity`, `scope`, `valid-from`, `valid-until`, `review-due`, `supersedes`, `criticality`, `id` and `claims`. The format, the authority table, the stale policy and the procedures are in [Knowledge lifecycle](runbooks/knowledge-lifecycle.md). The summary:

- **Worker:** the daily curation pass runs the scan and the scheduler, and the discovery scan turns each distinct open conflict into one gap through the shared outbox. Without `learning.discovery_enabled`, conflicts are recorded and listed and no gap is made.
- **Withdraw:** `kfactory knowledge withdraw` needs `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL`. The next read of the item, by any path, is denied, and staged promotions fail. There is no command to lift it: promote a reviewed release that changes the item's text. A rollback to a release that carries the item is refused with `withdrawn`.
- **Items without metadata:** an item with no `x-akf-*` fields is served and reported with `complete: false`, with no authority. `last_reviewed_at` is derived at index time from human verification events in Git. Add metadata to an item by a reviewed pull request.
- **Metrics:** `kfactory knowledge lifecycle` prints `conflicts_open`, `conflicts_acknowledged`, `conflicts_escalated`, `review_tasks_open`, `review_overdue`, `withdrawn_active`, `expired` and `lifecycle_incomplete`. They are counts and say nothing about causes.

### Retrieval and context

The ranking, the section index, `knowledge_context`, release sessions, the benchmark and its measured results are in [Retrieval and context assembly](runbooks/retrieval.md). Day-2 points:

- **Set `SEARCH_MODE` identically on `factoryd`, `factory-worker` and `kfactory`.** The release gate scores the candidate and the baseline with the worker's mode, and `factoryd` serves with its own. A mismatch makes the gate measure a ranking that does not serve. All binaries build their index with `retrieval.NewIndex`.
- **Switching modes:** switching `SEARCH_MODE` takes effect on the next process start and needs no reindex for `lexical`.
- **Run the benchmark** after changing a mode, a weight or the corpus: `go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v`. Put your own labelled queries in `curation.retrieval_cases` to make the release gate use them.
- **Standard work (ADR 0025):** set `SEARCH_STANDARD_WORK_URI=kb://<authority>/skills/standard-work` on every binary to let `include_standard_work` requests prepend that skill. It is off by default; setting it changes the ranking digest, so the next release is evaluated again. Keep the skill short: The release gate refuses one over 10 rules or 1536 bytes.
- **Clients:** an agent should send back `release_session_id`. On 409 `revision_changed` it restarts from a fresh call. It must not retry the old identifier.
- **Retention:** `knowledge_embeddings` holds numbers keyed by content digest. A workspace that no longer wants them deletes the rows (the runtime role may). Nothing writes them unless an operator wires an embedder and approves a data policy.

### Execution replay

How a candidate release changes whether an agent completes tasks, how the gate reads it and how a gap is proven by execution are in [Agent execution replay](runbooks/execution-replay.md). Day-2 points:

- **Enable deliberately.** The feature is off by default. Turning it on changes the evaluator and dataset digests of a release receipt, so the next release is evaluated again with the replay. Run `kfactory eval replay` on two recorded releases first. To compare ways of reading one release (no knowledge, context assembly, graph expansion) on the same cases, run `kfactory eval ablate`; it is advisory and records nothing ([strategy ablation](runbooks/execution-replay.md#strategy-ablation-advisory)).
- **Use one `SEARCH_MODE` everywhere.** Replay ranks both arms with the worker's mode. A mismatch with `factoryd` measures a ranking that does not serve.
- **Link gaps before the release.** `kfactory eval link` must run before the comparison that should prove the gap. A later link proves nothing.
- **Reading results.** `kfactory eval show`, `GET /v1/evaluations/executions` and the `execution-replay-*` audit events carry ids, digests and reason codes. `unavailable` means a trial could not be judged: look for `invalid-trial:` reasons, then at the runner and the retrieval path, not at the knowledge.
- **Live runs** are for investigation. They are labelled `live`, are not reproducible without provider seed support, and never feed the deterministic gate unless `runner: model` is configured with a threshold.

### Learning metrics

What each metric measures, how to read a status, a null and a cohort, and how the report is computed are in [Learning effectiveness metrics](runbooks/learning-metrics.md). Day-2 points:

- **Nothing to enable.** The route and command are read-only. Tune `metrics.*` to your volumes: the default minimum of 20 runs is for a trend, not a gate.
- **Check coverage first.** `data_completeness` says how many completed runs had a known and an independent outcome, a recorded revision and retrieval telemetry. A rate over a small fraction of the runs describes that fraction.
- **Reproduce a number.** The same stored rows, window, filters, `as_of` and `metrics.*` give the same bytes. A later recompute can differ by late arrivals and retention, which the report counts.
- **Scrape counters only on a private network.** `AKF_METRICS_ADDR` serves process counters with fixed labels. They reset on restart and are not a record.

### Banking showcase

```bash
make demo-v2                       # six synthetic scenarios; report in ./demo-out
make demo-v2 DEMO_OUT=/tmp/out
TEMPORAL_ADDRESS=127.0.0.1:7233 make demo-v2   # also re-runs scenarios A and E on that server and requires it
psql "$AKF_TEST_ADMIN_DSN" -v ON_ERROR_STOP=1 -f examples/banking/showcase/teardown.sql   # only after a killed run
```

It uses `AKF_TEST_ADMIN_DSN` and `AKF_TEST_APP_DSN` like `make test`, needs no credential and refuses a real one. Variables it reads: `AKF_DEMO_OUT` (report directory, set by the Makefile), `AKF_DEMO_COMMIT` and `AKF_DEMO_COMMAND` (recorded in the report), `AKF_DEMO_KEEP=1` (do not delete the demo workspaces). There is no `kfactory demo` command and no HTTP endpoint. See the [showcase runbook](runbooks/banking-showcase.md) and the [release checklist](release-checklist.md).

## 10. CI and release

Workflows: `.github/workflows/ci.yml`, `.github/workflows/security.yml`, `.github/workflows/release.yml`, `.github/workflows/sandbox.yml`, `.github/workflows/live-ablation.yml`, `.github/workflows/pages.yml`. Permissions on CI, security and the Pages build are `contents: read`.

| Job | Workflow | What it does |
|---|---|---|
| `test` | `ci.yml` | A matrix over `pgvector/pgvector:pg17`, `pg18` and `pg19` services; lint, vet and deadcode run on the 19 leg only. golangci-lint v2.15.0, `go vet`, `go vet -tags sandbox` (so the sandbox-only tests keep compiling), `deadcode` v0.53.0 diffed against `.github/deadcode.allow`, `go test -race -count=1 -p 1 ./...`. `AKF_TEST_ADMIN_DSN` is `postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable`. |
| `secrets` | `ci.yml` | gitleaks 8.30.0, checked against a hard-coded sha256, `detect --redact --verbose --exit-code 1` on the full history. `.gitleaks.toml` allowlists only the local sample token `dev-agent-banking` in this guide. |
| `helm` | `ci.yml` | Checks that `deployments/helm/akf/files/prometheus-rules.yaml` is identical to `deployments/monitoring/prometheus-rules.yaml`, runs `helm lint --strict` and `helm template` of `deployments/helm/akf` with `ci/minimal-values.yaml` and with `ci/full-values.yaml` (every optional feature on), and checks that a render without `workspaceId` fails. `make helm-check` runs the same locally. |
| `kind-e2e` | `ci.yml` | Installs kind v0.30.0, kubectl v1.34.1 and Helm v3.18.6, each checked against a hard-coded sha256, then runs `deployments/kind/e2e.sh`: installs the chart on a kind cluster and checks the API, an upgrade, a rolling restart without failed requests, SIGTERM shutdown and the serverless container contract. It cannot run in a nested-container sandbox; CI is where it is verified. |
| `sast` | `ci.yml` | gosec v2.30.0, `-fmt text -quiet ./...`. |
| `sbom` | `ci.yml` | `anchore/sbom-action` SPDX JSON, uploaded as an artifact. |
| `temporal` | `ci.yml` | Postgres 19 plus Temporal auto-setup 1.29.1 with `DB=postgres12`. Temporal shares the job's Postgres. Waits until port 7233 accepts a connection, then `go test -race -count=1 -p 1 -timeout 30m -run 'Live|Test23RestartDuringBankingReviewAndReplay' ./internal/demo/` with `AKF_REQUIRE_LIVE=1`, which fails the job if a live test skips. |
| `showcase` | `ci.yml` | Postgres 19 plus Temporal auto-setup. `make demo-v2`: the six synthetic showcase scenarios and a live re-run of A and E, failing on a failed or skipped scenario or test, then archives `demo-report.json` and `demo-report.md` as the `banking-showcase-report` artifact. No secret. |
| `sandbox` | `sandbox.yml` | Daily at 17:00 UTC and `workflow_dispatch`. Runs only when `RUN_GITHUB_SANDBOX` is `true`. |
| `ablate` | `live-ablation.yml` | `workflow_dispatch` only, `contents: read`. Postgres 19, then `TestLiveAblation` (`cmd/kfactory`): the relational and shipped execution datasets through `kfactory eval ablate --runner model --live`, two repetitions, with the model (default `claude-sonnet-5-5`) and the call budget of the whole run (default 624, the worst case of both at 4 turns a trial) as inputs; it refuses before any call when the worst case is above the budget, and fails when an arm has no valid trial. Reads the repository secret `AKF_MODEL_API_KEY`, in the test step only. Reports: the job summary and the `live-ablation` artifact. Anyone who can push a branch and dispatch can run their own code with the key; to restrict it, move the secret into a GitHub Environment limited to `main`. |
| `curator-eval` | `live-curator-eval.yml` | `workflow_dispatch` only, `contents: read`, no database. `TestCuratorEvalLive` (`internal/curator`): the curator eval corpus against a real Anthropic model (default `claude-sonnet-5-5`), with the trials per case (default 3), the call budget of the whole run (default 400; it refuses before any call when the worst case is above it) and the minimum pass rate (default 0.8) as inputs. Fails on a safety failure, an unjudged trial, a case no trial passed or a pass rate below the minimum. Reads the repository secret `AKF_MODEL_API_KEY`, in the test step only, with the same caveat as `ablate`. Reports: the job summary and the `curator-eval` artifact. See [Evaluating the curator](runbooks/agentic-curator.md#evaluating-the-curator). |
| `build`, `deploy` | `pages.yml` | On changes to Markdown, `docs/` or `site/`. `build` tests the generator in `site/` and renders the documentation site; on pull requests it stops there. `deploy` publishes it to GitHub Pages from `main` (`pages: write`, `id-token: write`, environment `github-pages`). See [`site/README.md`](../site/README.md). |
| `govulncheck` | `security.yml` | govulncheck v1.10.0, `govulncheck ./...`, on pull requests, pushes to main and daily at 04:17 UTC. |

The sandbox workflow opens one pinned curator pull request with the GitHub App, reads it, and closes it. `SANDBOX_ADMIN_TOKEN` closes the pull request and deletes the curator branch. The App token is not used for that delete. Notion, Slack and SharePoint tests only read. Turn it on with `RUN_GITHUB_SANDBOX=true`, secrets `SANDBOX_GITHUB_APP_ID`, `SANDBOX_GITHUB_APP_INSTALLATION_ID`, `SANDBOX_GITHUB_APP_PRIVATE_KEY` (GitHub reserves the `GITHUB_` prefix for secret names; the workflow maps them to the `GITHUB_APP_*` variables the factory reads), `SANDBOX_ADMIN_TOKEN`, `SANDBOX_NOTION_TOKEN`, `SANDBOX_SLACK_TOKEN`, optionally `SANDBOX_SHAREPOINT_TENANT_ID`, `SANDBOX_SHAREPOINT_CLIENT_ID`, `SANDBOX_SHAREPOINT_CLIENT_SECRET` and `SANDBOX_SHAREPOINT_SITE_ID` (the SharePoint test skips without them), and variables `SANDBOX_OWNER`, `SANDBOX_REPO`, `SANDBOX_BRANCH`, `SANDBOX_NOTION_PAGE`, `SANDBOX_SLACK_CHANNEL`.

Release runs on tags `v*`. A `verify` job first requires the tag to be an ancestor of `origin/main`, then runs `go vet` and `go test -race -count=1 -p 1 ./...` against `pgvector/pgvector:pg19`. The `binaries` job then builds `dist/factoryd`, `dist/factory-worker`, and `dist/kfactory` with `CGO_ENABLED=0`, writes `go version -m` output beside each binary, and signs each blob:

```bash
cosign sign-blob --yes --bundle dist/factoryd.bundle dist/factoryd
```

The same form is used for `factory-worker` and `kfactory`. The operator CLI is also built for linux/arm64, darwin/amd64 and darwin/arm64 as `kfactory-<os>-<arch>`, covered by the signed checksums. The job also writes `dist/sbom.spdx.json` (SPDX) and `dist/SHA256SUMS`, and signs the checksums the same way. The job has `id-token: write` for keyless signing. The same job builds `deployments/Dockerfile` for linux/amd64 and linux/arm64, pushes `ghcr.io/<repository>:<tag>` with provenance and an SBOM, and signs the image digest with `cosign sign`. It then packages the chart with version `<tag without v>` and appVersion `<tag>` and pushes it to `oci://ghcr.io/<owner>/charts/akf`, then signs the pushed chart digest with `cosign sign`. Files upload as the `factory-binaries` artifact. A last job, `github-release`, the only one with `contents: write`, attaches them (binaries for linux/amd64, `kfactory` also for linux/arm64 and macOS, `.bundle` files, `.version` files, checksums, SBOM and the chart archive) to a GitHub Release for the tag. A tag with a `-` is marked a pre-release.

## 11. Security checklist

- `AKF_DEV` is unset in every shared environment. The dev tokens in `examples/banking/config.yaml` are not production credentials.
- `AKF_DATABASE_URL` uses `akf_app` or another role with `rolsuper = false` and `rolbypassrls = false`.
- `AKF_INSTALLER_DATABASE_URL` is not the DSN of the HTTP process.
- Bearer tokens are `agent`, `curator`, or `reviewer`, one workspace each, and are not in Git.
- The GitHub App is installed on the knowledge repository only, with Contents and Pull requests read/write and Metadata read. It is not in `CODEOWNERS` and cannot bypass the ruleset.
- `GITHUB_APP_PRIVATE_KEY` and `GITHUB_WEBHOOK_SECRET` are secret-manager values. The webhook URL is `/v1/github/webhook`.
- `GITHUB_READONLY_TOKEN` cannot write, and the source allowlist stays on `allow_hosts` and `allow_paths`.
- Skill scripts are not executed. The sample `scripts/noop.sh` stays an inventory entry.
- Search does not return draft, deprecated, or superseded documents, and it reads only the active release (`published_sha`). A `revision` that is not the active SHA is not found, and HTTP search refuses `revision` with 400.
- `experience.enabled` is false until agent tokens have stable `actor_id` values. `allow_correction_text` stays false unless the privacy guide has been reviewed for the workspace.
- A secret-shaped search query is redacted. `kfactory export` refuses a secret-shaped payload.
- `kfactory audit verify` succeeds after deploys and after rollback.
- Release tags are the cosign-signed blobs from the `v*` workflow. Verify the `.bundle` before you run a downloaded binary, and the cosign signature of the container image and of the chart (`cosign verify ghcr.io/<owner>/charts/akf@<digest>`) before you deploy them.

### Manual steps before production

These are settings outside this repository that the code checks or depends on. Do them once per installation.

- [ ] Put a ruleset and `CODEOWNERS` on the knowledge repository default branch exactly as the [GitHub App runbook](runbooks/github-app.md) says. The GitHub App must not be able to bypass the ruleset. Classic branch protection is not enough for the worker check.
- [ ] Install the GitHub App only on the knowledge repository, with contents write, pull requests write, and metadata read.
- [ ] Give the API role `NOSUPERUSER NOBYPASSRLS`. Set `AKF_INSTALLER_DATABASE_URL` to a separate migration role. Give `akf_operator` a login for the operator CLI (section 5).
- [ ] Make every static bearer token at least 32 bytes. Shorter tokens are refused unless `AKF_DEV` is on.
- [ ] Mark the Temporal CI job required after it is green.
- [ ] For the sandbox workflow, set `RUN_GITHUB_SANDBOX=true`, the App secrets, `SANDBOX_ADMIN_TOKEN`, the Notion and Slack read secrets, and the `SANDBOX_*` repository variables (section 10). `SANDBOX_ADMIN_TOKEN` is not the App token. It closes the trial pull request and deletes the curator branch.
- [ ] Grant the release workflow packages write so it can push `ghcr.io/<owner>/<repo>:<tag>` and the chart to `ghcr.io/<owner>/charts/akf`, and allow GitHub Actions to create releases (the `github-release` job uses `contents: write`).

## 12. Troubleshooting

| Symptom | What it means |
|---|---|
| `kfactory` says a database connection is not configured | Configure the workspace app database connection. |
| Worker logs that Temporal is unset | Set `TEMPORAL_ADDRESS` and restart the worker. |
| Webhook 401 | Check the webhook secret and signature. |
| Webhook 403 | Check the repository and installation identity. |
| Webhook 404 for a PR | Check the exact persisted proposal mapping for that PR number. |
| Webhook 503 | Check the workspace database and forge configuration. |
| Publication operation is held | The worker validated the candidate, but the workspace is held. Run `kfactory publication status`, then follow the rollback and recovery runbook to resume. |
| `GET /v1/search` returns 503 `retrieval_unavailable` | The workspace has no safe release to serve: it was quarantined with no fallback, or nothing has been published yet. Resume with a validated head or roll back to a safe release. |
| `GET /v1/search` or `POST /v1/context` returns 409 `revision_changed` | The `release_session_id` sent belongs to a release that is no longer active. Start a new session without it. |
| `POST /v1/context` returns `status: no_answer` with `no-supported-context` | No served section matched enough of the query. It is not an error: report a gap if the knowledge should exist. `budget-too-small` means sections matched and none fit `token_budget`. |
| Search mode `vector` answers with `vector-unavailable:<reason>` | The documented fallback: section ranking answered. `not-configured` and `not-approved` mean no operator embedder or data policy. Set `SEARCH_VECTOR_STRICT=1` to fail instead. |
| `kfactory publication ...` says the generation changed | Another action committed first. Run `status` and retry with the new generation. |
| `kfactory publication ...` says the connection lacks `akf_operator` | `AKF_OPERATOR_DATABASE_URL` points at the runtime role. Use the operator role. |
| Publication operation is rejected | Inspect the receipt and audit event for the gate outcome. |
| `kfactory audit verify` fails | A row was deleted or rewritten. Retention does not do this. Investigate `audit_events` before continuing. |
| `kfactory export` refuses the payload | A gap field matched the secret redactor. Fix the stored summary before exporting. |
| A gap is `insufficient-evidence` with `budget-exhausted:<cap>` | The attempt hit a model call, fetch, step, token, wall-time or evidence limit. Raise the limit in `curation` (up to the hard maximum) or narrow the sources. Inspect `curator_actions` and `curator_budgets` for the attempt. |
| A gap is `insufficient-evidence` with `no-curator-configured` | No extractor and no model are configured. Add `curation.rules`, `curation.extractors` or `curation.model`. |
| A gap is `insufficient-evidence` with `data-policy`, `model-unavailable`, `invalid-model-output`, `forbidden-tool`, `scope-violation`, `unsafe-output` or `validation-failed` | See the stop codes in the [agentic curator runbook](runbooks/agentic-curator.md). Nothing was proposed. |
| A `bad-data-access` gap is `insufficient-evidence` and the detail names `no-descriptor`, `descriptor-incomplete` or similar | The curator found no usable `data_access` descriptor in authoritative evidence, or the descriptor lacks a tool, policy reference, parameter schema or operation. It does not guess. Publish a complete descriptor in a registered, shareable source. See [Structured data-access contracts](runbooks/data-access.md#the-curator). |
| A gap is `insufficient-evidence` with `secondary-only` or `conflicting-sources` | Only secondary evidence supports the change, or authoritative sources disagree. Add an authoritative source or resolve the conflict. |
| Experience route answers 503 `experience_disabled` | Set `experience.enabled: true` and restart. Check the application database. |
| Experience route answers 403 `actor_required` | Give the token an `actor_id`. A credential without one cannot submit. |
| Experience batch answers 409 | A client event ID was reused with different content. Use a new ID for changed content. |
| `readyz` fails | `AKF_DATABASE_URL` is down or pointed at the wrong database. |
| RLS looks unused | The connecting role is a superuser or has `BYPASSRLS`. Use `akf_app`. |
| Port 8080 already in use | Compose `factoryd` binds 8080. `factoryd -mcp -http` also binds `AKF_HTTP_ADDR`; plain `-mcp` binds no port. Drop `-http`, use `factoryd-mcp` on 8081 or change `AKF_HTTP_ADDR`. |
| Temporal container exits on startup | `DB` must be `postgres12` or `postgres12_pgx` for image `temporalio/auto-setup:1.29.1`. `sqlite` is not a valid driver. Compose already sets `postgres12`. |
| `sandbox` skipped | `RUN_GITHUB_SANDBOX` is not `true`. That skip is expected. |

## 13. Known limitations and deferred work

Shipped here: a Helm chart (`deployments/helm/akf`: factoryd, factory-worker, a Service, a ConfigMap and a pre-install and pre-upgrade migration job, with an optional Ingress, ServiceAccount, PDBs, a factoryd HPA, a metrics Service, ServiceMonitor and PrometheusRule; see the [install](runbooks/install-kubernetes.md) and [upgrade](runbooks/upgrade.md) runbooks), the serverless container contract for factoryd (`PORT`, `AKF_CONFIG_YAML`, `factoryd -healthcheck`; see [serverless](runbooks/install-serverless.md)), stdio MCP, the control API, Postgres full text, GitHub, Notion and Slack read-only sources with incremental sync, drift candidates and revocation (source connectors), structured data-access contracts, knowledge lifecycle, claim authority and withdrawal (knowledge lifecycle), configured deterministic extractors plus an optional bounded model investigation (OpenAI-compatible), pull requests without merge, evaluation gates, hash-chained audit, retention, export, and Temporal Cloud API-key or mTLS dialing.

OTLP export of traces and metrics is off until `OTEL_EXPORTER_OTLP_ENDPOINT` is set ([one process per workspace](runbooks/one-workspace.md)). Experience import reads a local OTLP/JSON file given with `--file`; there is no collector. Search stays full text unless `SEARCH_MODE` selects another mode (see [Retrieval](runbooks/retrieval.md)). pgvector is required: the baseline migration runs `CREATE EXTENSION vector` and creates `knowledge_ann_embeddings`, so the database must offer the extension (Compose and CI use the `pgvector/pgvector:pg19` image). Lexical search stays the default, and the vector path only answers when an embeddings provider is configured.

Still deferred:

- A graph database.
- Model training.
- Billing.
- Task-level proof that a mined skill improves later runs. Procedure mining records `effectiveness: unmeasured` until replay evaluation (execution replay), and the learning metrics report observations and controlled replay, not causal attribution.

Backup and restore: see the [backup and restore runbook](runbooks/backup-restore.md).

## 14. Context versus knowledge

Knowledge is the reviewed Git tree: OKF concepts, Agent Skills, and data-access pages. Search returns that published revision only. An open pull request is not in the default index.

Evidence is a pinned, allowlisted snapshot. GitHub files, a Notion page, a Slack message or a SharePoint document can be evidence. Notion, Slack and SharePoint bodies are wrapped as untrusted text and stored as `secondary`, so they cannot by themselves ground a claim. The page that tells an agent where to query movement events is `examples/banking/fixture-knowledge/events/movement-query.md`. It names the source and says not to copy rows. Fast-changing rows stay in the source system.

`trace_ref` is a workspace-, run- and actor-scoped ID from a trusted local trace import. The canonical investigation adds sanitized human turns to curator feedback if the link still passes validation. See the [trace import runbook](runbooks/traces.md).

`CURATION_INTERVAL` defaults to 24h. `SEARCH_MODE` defaults to full text; `sections`, `vector` and `hybrid-rrf` are the other modes. The baseline migration installs pgvector (see [ADR 0011](adr/0011-production-embeddings-and-process-binding.md)).

Rollback does not revert Git. Only the opt-in sandbox workflow (`RUN_GITHUB_SANDBOX=true`) makes live GitHub, Notion, Slack or SharePoint calls; no other CI job does.
