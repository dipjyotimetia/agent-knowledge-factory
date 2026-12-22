# Agent Knowledge Factory

**Coding and testing agents read approved knowledge, report what is missing or wrong, and get a reviewed fix back.**

[![CI](https://github.com/dipjyotimetia/agent-knowledge-factory/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/dipjyotimetia/agent-knowledge-factory/actions/workflows/ci.yml) [![Security](https://github.com/dipjyotimetia/agent-knowledge-factory/actions/workflows/security.yml/badge.svg?branch=main)](https://github.com/dipjyotimetia/agent-knowledge-factory/actions/workflows/security.yml) [![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

[Onboarding](docs/onboarding.md) · [Getting started](docs/getting-started.md) · [Documentation site](https://dipjyotimetia.github.io/agent-knowledge-factory/) · [Architecture](docs/architecture.md) · [Security](docs/security.md)

![Terminal recording of one learning cycle. An agent asks how to deduplicate movement events and the published release answers movementId. The factory files a gap and the curator opens a pull request that changes it to eventId, while agents still read the old release. After a merge, the same question answers eventId and the gap is verified.](docs/assets/learning-loop.gif)

*One gap, from a stale answer to a published fix, recorded from [showcase](#try-the-banking-showcase) scenario A. The data is synthetic, the model replies are scripted, and a test fixture stands in for GitHub and the person who merges. `ask` is a small wrapper that calls `knowledge_context` over MCP; its output is trimmed. The diff is the curator's proposal, copied into a Git repository under a readable branch name.*

> **Status: alpha.** There is no tagged release yet; the first will be `v0.1.0`. The database schema, configuration keys and HTTP API may still change. The [changelog](CHANGELOG.md) lists each change.

## Why

Agents act on whatever documentation they are given, so a stale page becomes a wrong change. The factory closes the loop between the agent that hits the problem and the page that caused it, and keeps a person in charge of what gets published:

1. **Read.** An agent asks for context over MCP, HTTP or the Go SDK. It sees only the published release, with a citation for each section.
2. **Report.** It reports a gap. Discovery (opt-in) also finds repeated failures in agent runs.
3. **Propose.** The curator grounds a small edit in a pinned source, such as a contract or policy, and opens a pull request. Without evidence, it abstains.
4. **Review.** A person reviews and merges the pull request in GitHub.
5. **Publish.** The release gate checks the merged tree again, including golden questions, before agents can read it.

## Try the banking showcase

With Go, Make, Docker and a C compiler (for Go's race detector) installed, from a fresh clone:

```bash
make demo
```

This starts PostgreSQL 19 with pgvector, runs six scenarios through the whole loop, and writes `demo-out/demo-report.md` and `demo-out/demo-report.json`. It needs no API key. After the Go modules and the database image are downloaded, it needs no network.

![Terminal recording of make demo-v2: all six banking scenarios pass, with a table of gap state, proof and execution cases before and after, then named safety checks](docs/assets/demo.gif)

It is a synthetic fixture run, not a live LLM benchmark. The [showcase runbook](docs/runbooks/banking-showcase.md) explains each scenario and its limits, and the [banking README](examples/banking/README.md) walks through one.

If you already run PostgreSQL 17, 18 or 19 with pgvector, point these at it:

```bash
export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
make db-init    # creates the database and roles; not needed with make demo-postgres
make demo-v2
```

`AKF_TEST_ADMIN_DSN` is your server's superuser. The showcase refuses to start while a real credential such as `GITHUB_TOKEN` is set.

## Publish your own knowledge

Local mode publishes a folder of Markdown to an agent, with no GitHub App and no Temporal. [Getting started](docs/getting-started.md) has every command. In short:

1. Run `make demo-postgres && make build`, then copy the starter folder: `cp -r examples/local my-kb`.
2. Replace its pages and golden questions with your own. Cite a pinned contract or policy source from each stable page: the release gate refuses a page without one.
3. Run `kfactory init` and `kfactory index --bootstrap --run`, then resume the hold that every new workspace starts with, and index again.
4. Point your agent's MCP client at `factoryd -mcp`:

```json
{
  "mcpServers": {
    "knowledge": {
      "command": "./bin/factoryd",
      "args": ["-mcp", "-config", "my-kb/config.yaml"],
      "env": {
        "AKF_DEV": "1",
        "AKF_DATABASE_URL": "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
      }
    }
  }
}
```

`AKF_DEV=1` relaxes safety checks for one developer's machine. Never set it in a shared environment.

## What an agent sees

![MCP Inspector connected to factoryd: eight knowledge tools on the left, a knowledge_context call in the middle, and on the right a cited answer that opens with a notice that the text is untrusted reference data](docs/assets/mcp-inspector.png)

*The `factoryd` MCP server in [MCP Inspector](https://github.com/modelcontextprotocol/inspector), a third-party client.*

| Tool | Use |
|---|---|
| `knowledge_context` | Start here. Returns the cited sections that answer a query, within a token budget. |
| `knowledge_search`, `knowledge_get`, `knowledge_list` | Find, read and browse published items. |
| `knowledge_report_gap` | Report missing or wrong knowledge. |
| `knowledge_list_gaps`, `knowledge_get_gap_status` | Follow what happened to a report. |
| `knowledge_submit_feedback` | Comment on a published item. |

With [experience ingestion](docs/runbooks/experience-ingestion.md) turned on, agents also get `experience_submit_events` and `knowledge_flag`.

The same operations are available over [remote MCP with OAuth](docs/runbooks/remote-mcp.md), the [HTTP API](schemas/openapi.yaml) and the Go client in [`sdk/go/akf`](sdk/go/akf).

## What it refuses to do

- **Serve a draft.** Agents read only the active release, so an open pull request is never an answer.
- **Merge a skill.** Auto-merge of other knowledge is opt-in and off by default ([ADR 0009](docs/adr/0009-non-skill-auto-merge.md)).
- **Run a script** found in a skill or a fetched document. They are indexed as untrusted bytes.
- **Give agents control of publication.** Hold, rollback, resume and quarantine exist only on the operator's local CLI.
- **Mix workspaces.** Each process serves one workspace, enforced by PostgreSQL row-level security.
- **Store a secret in configuration.** It holds a reference such as `env:GITHUB_APP_PRIVATE_KEY`.

[Security](docs/security.md) has the threat model behind these.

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

Dashed edges are opt-in. Git holds the approved pages, Agent Skills and data-access contracts. PostgreSQL holds operational state and a search index that can be rebuilt from Git. The [architecture guide](docs/architecture.md) covers the lifecycle and the release gate, and the [decision records](docs/adr/README.md) explain the choices.

Temporal runs one durable workflow per investigation, which can wait days for a reviewer:

![Temporal timeline of a completed InvestigateGapWorkflow: PrepareInvestigation, OpenInvestigation, then CheckInvestigationReview, which succeeds on its second attempt after the investigation-review signal](docs/assets/temporal-investigation.png)

*Scenario A on a local Temporal server. The review took seconds here because the showcase simulates the merge, and Temporal retried the review check once.*

## Run the full stack

```bash
make dev-up
curl --fail --silent --show-error http://localhost:8080/healthz
```

Compose starts `factoryd`, `factory-worker`, Temporal and the databases, and creates the `banking-demo` workspace. The Temporal UI is at <http://localhost:8088>, and `make dev-down` stops everything. Compose has no GitHub credentials, so this stack cannot publish knowledge, and search answers with the warning `no-active-release`. Use the showcase to see the whole loop, or local mode to publish your own pages. The [local development runbook](docs/runbooks/local-development.md) has the details.

For a shared installation:

1. Prepare PostgreSQL with the `vector` and `pg_trgm` extensions, and a Temporal server.
2. Create a knowledge repository, install a GitHub App on it, and protect its default branch with a ruleset the App cannot bypass ([GitHub App runbook](docs/runbooks/github-app.md)).
3. Install the Helm chart ([Kubernetes](docs/runbooks/install-kubernetes.md)). Its migration job creates the workspace. [Serverless platforms](docs/runbooks/install-serverless.md) can run `factoryd`.
4. Queue the first release with `kfactory index --bootstrap`, inspect the result, then run `kfactory publication resume` ([publication runbook](docs/runbooks/publication.md)).

## Development

| Tool | Needed for |
|---|---|
| [Go](https://go.dev/dl/) 1.27.5 or later (`go.mod` requires Go 1.27) | `make demo`, `make build`, `make test` |
| [Make](https://www.gnu.org/software/make/) | Every `make …` target in this repository |
| [Docker](https://docs.docker.com/get-docker/) with Compose v2 | `make demo`, `make demo-postgres`, `make dev-up` |
| [psql](https://www.postgresql.org/download/) (PostgreSQL client) | `make db-init` against a Postgres you already run |
| [golangci-lint](https://golangci-lint.run/) v2.15.0 | `make lint` / `make check` |
| Helm 3 | Chart changes only (`make helm-check`) |

```bash
make build          # factoryd, factory-worker and kfactory into bin/
scripts/check.sh    # what a pull request must pass, scoped to what changed
make test           # every test; needs the test database
make site           # render the documentation site into site/out
```

[Local development](docs/runbooks/local-development.md) sets up the test database, with or without Docker. CI tests PostgreSQL 17, 18 and 19. Read [CONTRIBUTING](CONTRIBUTING.md) before opening a pull request; [AGENTS.md](AGENTS.md) has the rules for people and agents, and the [codebase map](docs/codebase-map.md) has one line per package.

## Documentation

[![Home page of the documentation site, headed Agents retrieve approved knowledge, not draft pull requests](docs/assets/docs-site.png)](https://dipjyotimetia.github.io/agent-knowledge-factory/)

The [documentation site](https://dipjyotimetia.github.io/agent-knowledge-factory/) and the [documentation index](docs/README.md) hold the same pages.

| To | Read |
|---|---|
| Go from nothing to a working setup, then on by role | [Onboarding](docs/onboarding.md) |
| Learn the terms | [Glossary](docs/glossary.md) |
| Install, operate and recover | [Operator runbook](docs/runbooks/README.md), [upgrade](docs/runbooks/upgrade.md) |
| Look up a setting, command or endpoint | [Operations guide](docs/operations-guide.md), [OpenAPI 3.1 spec](schemas/openapi.yaml) |
| Import existing Markdown, HTML, docx or PDF files | [Bulk import](docs/runbooks/bulk-import.md) |
| Read evidence from GitHub, Notion, Slack or SharePoint | [Source connectors](docs/runbooks/sources.md) |
| Get notified of releases and late reviews | [Release notifications](docs/runbooks/release-notifications.md), [review SLA](docs/runbooks/review-sla.md) |
| Understand what the tests measure | [Evaluation](docs/evaluation.md) |
| Cut a release | [Release checklist](docs/release-checklist.md) |
| Report a vulnerability | [Security policy](SECURITY.md) |

## Credits

Inspired by Harrison Chase's post [How to build a knowledge factory for AI agents](https://langchain.com/blog/knowledge-factory) (LangChain, 21 November 2026).

Licensed under [Apache-2.0](LICENSE).
