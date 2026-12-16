# Agent Knowledge Factory

Agent Knowledge Factory helps coding and testing agents retrieve approved knowledge and report gaps. A curator turns evidence-backed findings into proposed changes. A human reviews and merges the pull request in GitHub, and the factory indexes the approved revision for future retrieval.

> **Status: alpha.** The first tagged release is `v0.1.0`. The database schema, configuration keys and HTTP API may still change between minor versions; the [changelog](CHANGELOG.md) lists each change, and the [upgrade runbook](docs/runbooks/upgrade.md) how to move between them.

![Terminal recording of make demo-v2: six banking showcase scenarios running against local PostgreSQL and writing demo-out/demo-report.md](docs/assets/demo.gif)

## Publish your own knowledge

To publish a folder of Markdown and search it from an agent over MCP, with no GitHub App and no Temporal, follow [Getting started](docs/getting-started.md). In short:

1. `make demo-postgres && make build`, then copy `examples/local/config.yaml`, your pages and your golden questions into one folder.
2. Cite a pinned contract or policy source from each page; the release gate refuses a page without one.
3. `kfactory init`, `kfactory index --bootstrap --run`, resume the hold, and point your agent's MCP client at `factoryd -mcp`.

An agent then calls `knowledge_context` for a task, `knowledge_get` for a page, and `knowledge_report_gap` when the answer is missing. The [glossary](docs/glossary.md) explains the terms.

## Try the banking showcase

From a fresh clone, with Docker and Go installed:

```bash
make demo
```

That starts PostgreSQL 19 with pgvector from `deployments/compose.yaml`, then runs `make demo-v2`. The showcase needs no API key and no network beyond the local database. It writes `demo-out/demo-report.json` and `demo-out/demo-report.md`. It is a synthetic fixture run, not a live LLM benchmark.

If you already have a local PostgreSQL 17, 18 or 19 with pgvector and the `akf_app` / `akf_operator` roles:

```bash
export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
make demo-v2
```

See the [showcase runbook](docs/runbooks/banking-showcase.md) and the [banking README](examples/banking/README.md).

### Prerequisites

| Tool | Needed for |
|---|---|
| [Go](https://go.dev/dl/) 1.27.5 or later (`go.mod` requires Go 1.27) | `make demo`, `make build`, `make test` |
| [Make](https://www.gnu.org/software/make/) | Every `make …` target in this repository |
| [Docker](https://docs.docker.com/get-docker/) with Compose v2 | `make demo`, `make demo-postgres`, `make dev-up` |
| [psql](https://www.postgresql.org/download/) (PostgreSQL client) | `make db-init` against a Postgres you already run |
| [golangci-lint](https://golangci-lint.run/) v2.15.0 | `make lint` / `make check` |
| Helm 3 | Chart changes only (`make helm-check`) |

`make demo` pulls `pgvector/pgvector:pg19` on first run. PostgreSQL 19 is the version CI and the release gate test ([ADR 0022](docs/adr/0022-postgresql-19-and-ann-recall.md)).

## Architecture

```mermaid
flowchart LR
    Agent["Coding or testing agent<br/>(MCP client or Go SDK)"] -->|"stdio MCP, Streamable HTTP MCP (OAuth 2.1), HTTP API"| API["factoryd<br/>HTTP API, stdio and HTTP MCP"]
    Operator["Operator"] --> CLI["kfactory CLI"]
    CLI -->|"Operator role: hold, rollback, resume, quarantine"| DB[("PostgreSQL 17–19 with RLS<br/>Workspace state and published index")]
    CLI -->|Start curation| Temporal["Temporal<br/>Workflows and schedules"]
    API -->|"App role: gaps, retrieval, experience, feedback"| DB
    API -->|Start or signal| Temporal
    Temporal -->|Dispatch tasks| Worker["factory-worker<br/>Investigate, sync, discover, gate, publish"]
    Worker -->|Sync allowlisted sources| Sources["GitHub, Notion, Slack<br/>and SharePoint"]
    Sources -->|Signed source webhooks| API
    Worker -.->|"Bounded curator calls (opt-in)"| Providers["OpenAI-compatible model<br/>and embedding APIs"]
    API -.->|"Query embeddings (opt-in)"| Providers
    Worker -->|Open gated PR, read default-branch head| Git["GitHub knowledge repository<br/>Approved Git history"]
    Reviewer["Human reviewer"] -->|Review and merge| Git
    Git -->|Signed PR and push webhooks| API
    Worker -->|Stage, run the release gate, promote| DB
```

Each process serves one workspace. Agents read only the active release of their workspace, so changes in open pull requests stay out of search. The worker turns agent-reported gaps, repeated failures found in experience events, and human feedback into investigations. The curator grounds every edit in a pinned evidence span or abstains, and a person merges the pull request in GitHub. Skills are never auto-merged. Auto-merge of other knowledge is opt-in and off by default ([ADR 0009](docs/adr/0009-non-skill-auto-merge.md)). Publication re-reads the merged tree, runs the release gate and promotes it. Publication control (hold, rollback, resume, quarantine) is available only to an operator on the local CLI. Dashed edges are opt-in.

`make build` stamps the binary version from `git describe` (a tag such as `v0.1.0` when you are on that tag, otherwise the short commit). An unstamped `go build` without those ldflags reports `dev`. Pushing a `v*` tag on `main` runs the [release workflow](.github/workflows/release.yml). See the [release checklist](docs/release-checklist.md).

Git holds the approved OKF concepts, Agent Skills, and data-access pages. PostgreSQL holds operational state and a rebuildable search index. Neither a graph database nor a model reranker is used: relationships are explicit rows, and a ranking change needs a held-out gain first ([ADR 0002](docs/adr/0002-knowledge-storage.md), [ADR 0006](docs/adr/0006-retrieval-sections-and-vector.md)). The banking repository, `dipjyotimetia/distributed-systems`, is a read-only evidence source.

See the [architecture guide](docs/architecture.md) for the knowledge lifecycle, publication gates, and interactive Archify diagram.

## Local stack (API and worker)

With Docker running, start the local stack and check the HTTP service.

```bash
make dev-up
curl --fail --silent --show-error http://localhost:8080/healthz
```

The stack starts `factoryd`, `factory-worker`, Temporal, and the databases, and a one-shot `factory-init` service creates the `banking-demo` workspace first (it is safe to re-run). Temporal UI is at <http://localhost:8088>. See the [local development runbook](docs/runbooks/local-development.md) to attach an MCP client and stop the stack.

Compose has no GitHub credentials, so it cannot publish knowledge and search returns no results with the warning `no-active-release` until something is published. To see the whole loop without GitHub, run `make demo` (or the [banking demo](#banking-demo) tests below); they use an in-memory forge.

### Database for tests

Against a Postgres you already run (not Compose):

```bash
make db-init
export AKF_TEST_ADMIN_DSN="postgres:///akf?host=/var/run/postgresql&sslmode=disable"
export AKF_TEST_APP_DSN="postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
make test
```

`make db-init` creates the `akf` database when it is missing, then the `akf_app` and `akf_operator` roles. It respects `AKF_TEST_ADMIN_DSN`, `AKF_INSTALLER_DATABASE_URL`, `DATABASE_URL`, and standard `PG*` variables. With Compose, prefer `make demo-postgres` (roles come from `deployments/postgres-init`).

### First search on a real installation

Search returns only a published release, and every new workspace starts held. The path from nothing to an agent's first search:

1. PostgreSQL with the `vector` and `pg_trgm` extensions, the `akf_app` runtime role and an installer role.
2. Temporal, reachable from the factory.
3. A GitHub knowledge repository, a GitHub App installed on it, and a default-branch ruleset the App cannot bypass ([GitHub App runbook](docs/runbooks/github-app.md)).
4. Install the chart, or run the binaries, with the workspace id, the repository and the App credentials. The migration job runs `kfactory init` ([install on Kubernetes](docs/runbooks/install-kubernetes.md)).
5. `kfactory index --bootstrap` queues a held bootstrap. The worker validates the default branch.
6. An operator inspects the receipt and runs `kfactory publication resume` from a workstation ([publication runbook](docs/runbooks/publication.md)).
7. An agent searches with its bearer token: `GET /v1/search?q=...`, or `knowledge_search` over MCP.

For local builds and tests, the repository uses Go 1.27.5 in CI, PostgreSQL 17 to 19 with pgvector for integration tests (CI runs all three), and golangci-lint v2.15.0 for linting. After configuring the test database as described in the runbook, run `make test`. Use `make build` to build the three binaries into `bin/`, and `make site` to render the documentation site into `site/out`.

## Banking demo

With the test database configured, run the learning-cycle integration test.

```bash
go test ./internal/demo -run '^TestBankingLearningCycle$' -count=1
```

Two agents report stale movement-event deduplication guidance, and the second report is linked as a duplicate. `InvestigateGapWorkflow` runs the bounded curator, which grounds its edit in a recorded Avro contract and proposes changing the key from `movementId` to `eventId`. The test simulates a human merge, confirms search sees the correction only after the publication service publishes it, checks targeted retrieval improvement with no critical regression, and then uses an operator rollback to restore the original revision. The test uses PostgreSQL and runs with recorded evidence, an in-memory publisher, and Temporal's test environment.

### Banking showcase

`make demo-v2` runs six synthetic scenarios (contract evolution, a mined test procedure, workflow behaviour, data access and drift, adversarial policy, publication recovery) through the public flows against PostgreSQL under the RLS application role, and writes `demo-out/demo-report.json` and a Markdown summary of what it measured. It needs no credential and no network. It is a synthetic fixture run, not a live LLM benchmark. From a fresh clone, `make demo` starts Compose Postgres and then runs it. See the [showcase runbook](docs/runbooks/banking-showcase.md), the [banking README](examples/banking/README.md) for the diagram and walkthrough, and the [release checklist](docs/release-checklist.md).

## Documentation

The [documentation index](docs/README.md) lists every guide and runbook by area. The same documentation is published as a reading site at <https://dipjyotimetia.github.io/agent-knowledge-factory/>.

- [Operator runbook](docs/runbooks/README.md) for install, day-2 ops, incidents, backup and release (links the topic runbooks).
- [Codebase map](docs/codebase-map.md) for one line per package, and [AGENTS.md](AGENTS.md) for contributor and agent rules.
- [Operations guide](docs/operations-guide.md) for environment variables, workspace setup, CLI commands, and HTTP endpoints.
- [Install on Kubernetes](docs/runbooks/install-kubernetes.md) and [upgrade](docs/runbooks/upgrade.md) for the Helm chart in `deployments/helm/akf`; [serverless platforms](docs/runbooks/install-serverless.md) (Cloud Run, Fargate, Container Apps) for factoryd.
- [Contributing](CONTRIBUTING.md), [security policy](SECURITY.md) and the [changelog](CHANGELOG.md).
- [Bulk import runbook](docs/runbooks/bulk-import.md) to seed a knowledge checkout from existing Markdown, HTML, text, docx and PDF files as draft concepts (`kfactory import`), for review in one pull request.
- [OpenAPI 3.1 spec](schemas/openapi.yaml) for every `/v1` route, its auth scheme, request and response shapes and the single error shape (`code`, `message`, `request_id`).
- [Release notifications](docs/runbooks/release-notifications.md) (signed webhooks when a release publishes) and the [review SLA](docs/runbooks/review-sla.md) (escalation of a pull request waiting for review). Both are off unless configured.
- [Security](docs/security.md) and the [GitHub App runbook](docs/runbooks/github-app.md) before configuring a live knowledge repository or credentials.
- [Architecture decisions](docs/adr/README.md), and [evaluation](docs/evaluation.md) for design context and coverage.
- [Banking showcase runbook](docs/runbooks/banking-showcase.md) and the [release checklist](docs/release-checklist.md).

## Credits

Inspired by Harrison Chase's post [How to build a knowledge factory for AI agents](https://langchain.com/blog/knowledge-factory) (LangChain, 21 November 2026).

Licensed under [Apache-2.0](LICENSE).
