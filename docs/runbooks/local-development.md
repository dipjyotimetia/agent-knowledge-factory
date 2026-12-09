# Local development

## Dependencies

- Go 1.27.4 (the module language version is 1.26.0, which is the Temporal SDK floor).
- PostgreSQL 19 with pgvector for `make test`.
- Docker, only for `make dev-up`.
- golangci-lint v2.15.0 for `make lint`.

## Database for tests

`make test` applies migrations as a superuser and then connects as `akf_app`, which is not a superuser and does not bypass row-level security.

```bash
make db-init
export AKF_TEST_ADMIN_DSN="postgres:///akf?host=/var/run/postgresql&sslmode=disable"
# Optional: the app role defaults to postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable
export AKF_TEST_APP_DSN="postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
make test
```

`AKF_TEST_OPERATOR_DSN` overrides the operator role in the same way. GitHub Actions sets `AKF_TEST_ADMIN_DSN` to the Postgres 19 service started by the workflow. No Temporal server is required for `make test`.

## Compose

```bash
make dev-up
curl -s localhost:8080/healthz
make dev-down
```

`make dev-up` starts Postgres 19, Temporal 1.29.1 (on its own Postgres 19), the Temporal UI on port 8088, `factoryd` on port 8080, and `factory-worker`. Before them the one-shot `factory-init` service runs `kfactory init` as the Compose Postgres superuser: it migrates, grants `akf_app` and creates the `banking-demo` workspace. It is idempotent, so on a later `make dev-up` it prints `workspace banking-demo already initialized` and exits 0. `factoryd`, `factoryd-mcp` and `factory-worker` start only after it succeeds, with `AKF_MIGRATE_ON_START=0` and only the `akf_app` URL, so no serving process holds the superuser URL; if they do not start, read `docker compose -f deployments/compose.yaml logs factory-init`. Published ports are bound to `127.0.0.1`. The Compose file is for one developer's machine only: fixed passwords, `AKF_DEV=1` and tag-pinned images make it unfit as a template for a shared environment. Compose sets `TEMPORAL_ADDRESS=temporal:7233` on `factoryd` and the worker.

`factoryd` serves the HTTP API. `factoryd -mcp` serves that same HTTP API and the MCP server on stdio in one process. It needs `AKF_DATABASE_URL` and `workspace.workspace_id`, and exits without them, because search and context read the published index. Compose keeps those as two services so a detached HTTP process does not take stdin:

```bash
docker compose -f deployments/compose.yaml run --rm -i --service-ports factoryd-mcp
```

`factoryd-mcp` listens on port 8081. Set `OTEL_EXPORTER_OTLP_ENDPOINT` to export traces and metrics over OTLP/HTTP (`internal/otelx`); it is off when unset. `kfactory experience import --format otel-json --file <path>` reads a local OTLP/JSON trace export. It does not start a collector.

Development tokens in `examples/banking/config.yaml` are loaded only when `AKF_DEV=1`, which Compose sets. Do not set `AKF_DEV` in a shared environment. Every process logs a warning when it is on, at error level so `AKF_LOG_LEVEL` cannot hide it.

### What works without a GitHub App

Compose has no GitHub credentials. On a cold start `factoryd` and the worker restart until Temporal accepts connections, then:

- `factoryd` serves `/healthz`, and `/readyz` once Postgres answers. It migrates the database itself with the installer URL. The workspace already exists: `factory-init` created it.
- The worker sets `AKF_REQUIRE_BRANCH_RULESET=0`, which is accepted only with `AKF_DEV`, so it skips the default-branch ruleset check and becomes ready. It polls Temporal and the publication queue.
- Publication does not work: without `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID` and `GITHUB_APP_PRIVATE_KEY` the worker cannot read the knowledge repository, so a release operation fails and search answers 503 `retrieval_unavailable`. The worker logs a warning for each failed attempt.

To see the whole loop (gap, curator, pull request, merge, publish, search) without GitHub, run the banking tests: `go test ./internal/demo -run '^TestBankingLearningCycle$' -count=1`, or `make demo-v2`. They use an in-memory forge and need only the test database. To run the Compose stack against a real knowledge repository, create a GitHub App as in the [GitHub App runbook](github-app.md), add the three `GITHUB_APP_*` variables to the worker and point `workspace.knowledge_owner` and `workspace.knowledge_repo` at your repository.

## Initialize a workspace

Compose does this for you (`factory-init`). Outside Compose, against the
database from `make db-init`, run init once; a second run is a no-op:

```bash
export AKF_INSTALLER_DATABASE_URL="postgres:///akf?host=/var/run/postgresql&sslmode=disable"
export AKF_CONFIG=examples/banking/config.yaml
go run ./cmd/kfactory init --workspace banking-demo
```

The production index command queues a held default-branch bootstrap. The local
banking fixture runs entirely against its test forge when you run
`go test ./internal/demo -run TestBanking`. See [publication and bootstrap](publication.md)
for the GitHub-backed worker.
