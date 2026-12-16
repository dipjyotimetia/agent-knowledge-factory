# Getting started: your own knowledge, no GitHub App

This guide publishes a folder of Markdown and searches it from an agent over
MCP. It needs PostgreSQL with pgvector and Go. It does not need a GitHub App,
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

## 2. A knowledge folder

Start from the banking fixture, then replace it with your own pages:

```bash
cp -r examples/banking/fixture-knowledge ./knowledge
```

The folder is an OKF v0.3 bundle ([architecture](architecture.md)): an `index.md` with
`okf_version` and an `x-akf-uri-prefix`, and one Markdown page per concept with
front matter. Hidden files and folders are ignored, so the folder can be a Git
checkout. The factory keeps the revisions it has seen in `knowledge/.akf-state`.

`./bin/kfactory validate ./knowledge` checks the bundle without a database.

## 3. Configuration

Copy `examples/banking/config.yaml` and replace the repository keys of the
`workspace` block with `knowledge_dir`:

```yaml
workspace:
  workspace_id: my-knowledge
  display_name: My knowledge
  knowledge_dir: ./knowledge
  default_branch: main
  retention_days: 30
```

Keep `curation.cases` and `sources`. They are what the release gate checks:

- **Evidence.** Every stable page cites at least one source the configuration
  pins and classifies as `contract` or `policy`. The banking pages cite the
  pinned `distributed-systems` repository. A GitHub source reads anonymously
  when `credential_ref` is omitted, within GitHub's anonymous rate limit; set
  `credential_ref: env:GITHUB_READONLY_TOKEN` to use a read-only token.
- **Golden cases.** `curation.cases` names at least 10 `documentation-gap`
  questions, 3 of them critical, that the published knowledge must answer
  ([evaluation](evaluation.md#the-release-gate-suite)).

## 4. Publish

```bash
kf() { ./bin/kfactory "$@" --config my-config.yaml; }

kf init                                        # migrate and create the workspace
kf index --workspace my-knowledge --bootstrap --run
```

`--run` validates the folder in this process, because local mode has no
worker. A new workspace is held, so the output ends with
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
      "args": ["-mcp", "-config", "my-config.yaml"],
      "env": {
        "AKF_DEV": "1",
        "AKF_DATABASE_URL": "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
      }
    }
  }
}
```

The tools are `knowledge.search`, `knowledge.context`, `knowledge.get`,
`knowledge.report_gap` and `knowledge.submit_feedback`
([operations guide](operations-guide.md#mcp-client)). Results are marked as untrusted
content.

## 6. Change the knowledge

Edit the folder and run `kf index --workspace my-knowledge --run`. After the
first release an edit is checked like a direct push to a protected branch: a
changed page is published only when its new claims are grounded in a pinned
`contract` or `policy` source. Otherwise the release is rejected with
`claim-evidence` and the previous release keeps serving. Add or re-pin the
source that supports the change, then run it again.

`kf publication hold`, `rollback` and `quarantine` work as in any deployment
([rollback runbook](runbooks/rollback.md)).

## Next

- Move to a GitHub repository and App to get pull requests, human review and
  the curator ([GitHub App](runbooks/github-app.md)).
- Turn on gap investigation with Temporal ([Temporal](runbooks/temporal.md)).
- [Glossary](glossary.md) of the terms these documents use.
