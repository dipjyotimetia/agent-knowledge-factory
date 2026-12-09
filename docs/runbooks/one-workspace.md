# One process per workspace

Each factoryd and factory-worker process serves exactly one workspace.

Set `workspace.workspace_id` in the config file, or override it with `AKF_WORKSPACE_ID`. The two must agree with every bearer token and every MCP principal. A token for another workspace is rejected when the process loads its config. A request that authenticates as another workspace is refused with `403 workspace_refused` and is not read. A worker activity whose input names another workspace is not run.

For a single-tenant install, give each workspace its own database. That is the default to choose: a backup, a restore, a retention run and an erasure then cover one workspace, and row-level security remains as defense in depth.

A second workspace may instead be a second deployment that points at the same database and a different id. Row-level security still isolates the rows: every tenant table is forced under the same `workspace_isolation` policy on `akf.workspace_id`, which each transaction sets once, together with the source authorization tags and the statement timeout. The process binding is the additional guard. Choose this only when one database for several workspaces is an operational requirement.

## Compose

`deployments/compose.yaml` runs Postgres 19 with pgvector and sets `AKF_WORKSPACE_ID=banking-demo` on factoryd, the MCP process and the worker. Copy the services and change the id, the ports and the config file for another workspace.

## Helm

`deployments/helm/akf` installs one workspace: a `factoryd` Deployment and Service, a `factory-worker` Deployment, a ConfigMap, and a pre-install and pre-upgrade Job that runs `kfactory init` with the installer database URL from a hook copy of the same config. `factoryd` runs with `AKF_MIGRATE_ON_START=0`, so only the Job holds the installer role. `workspaceId` (required) becomes `AKF_WORKSPACE_ID` and `workspace.workspace_id`. Install it again under another release name for another workspace. The chart does not contain secret values: the runtime and installer database URLs, an optional embedding key (`AKF_EMBEDDINGS_API_KEY`) and `env.extraSecret` or the per-workload `factoryd.extraSecret`, `worker.extraSecret` and `migrate.extraSecret` (GitHub App values, tokens; the worker's is required while it is enabled) come from secrets that already exist, and the config stores `env:NAME` only. The [install runbook](install-kubernetes.md) walks through a first install.

## Embeddings

Leave `embeddings.provider` empty to keep lexical search and to call no provider. `hash` is local. `openai` is an OpenAI-compatible HTTP endpoint (OpenAI, Azure OpenAI, Ollama on loopback, vLLM). Set `base_url`, `model`, `dimensions`, `model_version`, `credential_ref: env:NAME` and `data_policy`. The worker then schedules `ReembedWorkspaceWorkflow`, which embeds served sections in batches and tracks the model version. Text that matches a secret rule is not sent, and personal data is sent redacted unless `allow_personal_data` is set. Set `allowed_hosts` to the provider host.

`SEARCH_MODE` stays lexical until you have a held-out gain. `hybrid-rrf` is the reciprocal-rank fusion of lexical search and the embedding pool.

## Traces

Set `OTEL_EXPORTER_OTLP_ENDPOINT` to an OTLP HTTP collector. The process exports traces and metrics. A span's `akf.request_id` is the `X-Request-ID`. Queries and knowledge text are not span attributes. Do not send the export to Langfuse or LangSmith.
