# Getting started: your own knowledge, no GitHub App

This guide publishes a folder of Markdown and searches it from an agent over
MCP. If you have not run the factory before, start with
[onboarding](onboarding.md), which walks through it once; this page explains
each part and how to use your own pages. It needs PostgreSQL with pgvector and Go. It does not need a GitHub App,
a knowledge repository or Temporal: that is local mode
([ADR 0027](adr/0027-simpler-runtime-for-v0.1.md)).

Local mode is for one operator trying the factory. It opens no pull request
and runs no curator, and nothing stops someone who can write to the folder
from changing it; the release gate still decides what is published. For a
shared deployment, where a person reviews every change, use the GitHub App
([operations guide](operations-guide.md)).

To see the whole loop first, including the curator and review, run the
[banking showcase](runbooks/banking-showcase.md) with `make demo`.

## 1. Database and binaries

```bash
make demo-postgres   # PostgreSQL 19 + pgvector in Docker, roles akf_app and akf_operator
make build           # bin/factoryd, bin/factory-worker, bin/kfactory
```

Any PostgreSQL 17, 18 or 19 with pgvector 0.8.7 or later works instead; run
`make db-init` against it to create the roles
([local development](runbooks/local-development.md)).

```bash
export AKF_INSTALLER_DATABASE_URL='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_DATABASE_URL='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_OPERATOR_DATABASE_URL='postgres://akf_operator:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_DEV=1     # development tokens and relaxed checks; never in production
```

## 2. A knowledge folder and configuration

`examples/local` is a complete starter: a minimal local-mode configuration, four
pages in `knowledge/` that cite the contract they come from, and golden cases
they pass. Copy it, publish it once as it is, then replace the pages, the cases
and the pinned source with your own:

```bash
cp -r examples/local my-kb
```

Relative paths in the configuration (`knowledge_dir`, `curation.cases`) are
read next to the configuration file when they do not exist in the working
directory, so the commands below work from the repository root.

The folder is an OKF v0.3 bundle ([architecture](architecture.md)): an `index.md` with
`okf_version` and an `x-akf-uri-prefix`, and one Markdown page per concept with
front matter. Hidden files and folders are ignored, so the folder can be a Git
checkout. The factory keeps the revisions it has seen in `knowledge/.akf-state`.

`./bin/kfactory validate my-kb/knowledge` checks the bundle without a database.

## 3. What the release gate needs

Local mode has no reviewer, so the release gate is the only check between an
edit and what agents read. It is the same gate as in a GitHub deployment, and
it needs two things from you before anything is published:

- **A pinned source for every stable page.** Each stable page must cite at
  least one source that the configuration pins to a commit and classifies as
  `contract` or `policy`. This is the factory's evidence rule: knowledge that
  agents act on has to point at the contract or policy it came from, at a
  version that cannot change under it. A page that cites only prose, or
  nothing, is rejected with `claim-evidence`. The example configuration pins
  the `distributed-systems` repository that the starter pages cite. For your
  own pages, add the repository that holds your API contracts, schemas or
  policies under `sources`, pin it with `pin_sha`, classify the paths, and
  cite it from the pages. Existing documents brought in with
  `kfactory import` land as drafts, which are not served and need no source
  until a change promotes them to stable
  ([ADR 0021](adr/0021-bulk-import.md)).
- **Golden questions.** `curation.cases` lists at least 10
  `documentation-gap` questions, 3 of them critical, that the published
  knowledge must answer ([evaluation](evaluation.md#the-release-gate-suite)).
  A missing or short file is rejected with `evaluation-suite` and a reason.

A GitHub source reads anonymously when `credential_ref` is omitted, within
GitHub's anonymous rate limit of 60 requests an hour for your address. When
that limit is hit, the error says so; set
`credential_ref: env:GITHUB_READONLY_TOKEN` and export a read-only token.

## 4. Publish

```bash
kf() { ./bin/kfactory "$@" --config my-kb/config.yaml; }

kf init                                        # migrate and create the workspace
kf index --workspace my-knowledge --bootstrap --run
```

`--run` does the worker's part in this process, because local mode has no
worker: it stores the current version of each configured source, which is what
the release gate reads, and then validates the folder. A source that cannot be
read is named, for example `source distributed-systems failed: rate-limited`. A new workspace is held, so the output ends with
`validated; the workspace is held`. Lift the hold, then process the queued
release:

```bash
kf publication status --workspace my-knowledge
kf publication resume --workspace my-knowledge --reason other --expected-generation <generation from status> --yes
kf index --workspace my-knowledge --run
```

The last line prints `mode normal` and the published revision. A rejection
names the reason: `claim-evidence` (a page cites no classified source),
`critical-retrieval` (a critical case failed) or `invalid-index` (the bundle
does not parse). Fix the folder and run `kf index --run` again.

## 5. Search, and connect an agent

```bash
kf search --workspace my-knowledge "movement lifecycle topic"
```

Agents read the same release over MCP on stdio. A client configuration:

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

`-mcp` serves stdio only. It never migrates the database: without
`AKF_INSTALLER_DATABASE_URL` it checks that `kfactory init` has run and says
so if not. Each agent session starts its own process, so several can run at
once. Add `-http` only for the one process that should also serve the HTTP
API on `AKF_HTTP_ADDR`.

The read tools are `knowledge_context` (start here: it answers a task in one
call), `knowledge_search`, `knowledge_get` and `knowledge_list`. Agents write
back with `knowledge_report_gap` and `knowledge_submit_feedback`; only
`category`, `summary`, `observed` and `expected` are required for a gap, and
the receipt says whether anything will investigate it. In local mode nothing
does: gaps wait in `kf gaps list` for you. Results are marked as untrusted
content ([operations guide](operations-guide.md#mcp-client)).

## 6. Change the knowledge

Edit the folder and run `kf index --workspace my-knowledge --run`. After the
first release an edit is checked like a direct push to a protected branch: a
changed page is published only when its new claims are grounded in a pinned
`contract` or `policy` source. Otherwise the page is left out: the output says
`left out "page.md": claim-evidence`, its last published text keeps being
served, and the other changes are published. Add or re-pin the source that
supports the change, then run it again.

`kf publication hold`, `rollback` and `quarantine` work as in any deployment
([rollback runbook](runbooks/rollback.md)).

## Next

- Move to a GitHub repository and App to get pull requests, human review and
  the curator ([GitHub App](runbooks/github-app.md)).
- Turn on gap investigation with Temporal ([Temporal](runbooks/temporal.md)).
- [Glossary](glossary.md) of the terms these documents use.
