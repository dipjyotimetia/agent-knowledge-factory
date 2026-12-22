# Onboarding

This page takes you from nothing to a working setup on one machine: you watch
the whole loop run, publish a first release, connect an agent to it, and see
the release gate refuse an edit it cannot verify. Then it sends you on
according to your role. You need no GitHub App, no Temporal server and no model
key for any of it.

Each step ends with what you should see. If you see something else, go to
[When something goes wrong](#when-something-goes-wrong).

**Joining a team that already runs the factory?** Read
[the idea](#the-idea-in-one-minute), then go to [your role](#6-pick-your-path).

## The idea in one minute

Agents act on the documentation they are given, so a wrong page becomes a wrong
change. The factory serves agents only knowledge that passed a release gate,
and turns what they report missing into reviewed fixes:

1. An agent **reads** the published release and gets cited sections.
2. It **reports a gap** when something is missing or wrong.
3. The **curator** proposes a small edit, grounded in a contract or policy, as a
   pull request.
4. A **person** reviews and merges it.
5. The **release gate** checks the merged pages again and publishes them.

Five words you will meet on this page (the [glossary](glossary.md) has the
rest):

| Word | Meaning |
|---|---|
| Workspace | One set of knowledge, one published release, isolated from every other. |
| Source | An external file read as evidence, pinned to a commit. |
| Release gate | The checks a folder or commit must pass before agents can read it. |
| Hold | Nothing is published until an operator resumes. Every new workspace starts held. |
| Generation | A counter that every publish and control action advances, so you cannot act on an old state by accident. |

Three programs do the work: `kfactory` is the operator's command line,
`factoryd` serves agents over MCP and HTTP, and `factory-worker` runs the
curator and publishes from GitHub. This page uses the first two.

## 1. Install the tools

| Tool | Check |
|---|---|
| Go 1.27.5 or later | `go version` |
| Make and a C compiler (Go's race detector uses it) | `make --version`, `cc --version` |
| Docker with Compose v2 | `docker compose version` |

No Docker? Any PostgreSQL 17, 18 or 19 with pgvector 0.8.7 or later works. Set
it up as in [local development](runbooks/local-development.md#database-for-tests),
use its connection URLs in step 3, and run `make demo-v2` instead of `make demo`.

```bash
git clone https://github.com/dipjyotimetia/agent-knowledge-factory.git
cd agent-knowledge-factory
```

Run everything below from this folder.

## 2. Watch the loop run

```bash
make demo
```

This starts PostgreSQL in Docker and runs six scenarios through the whole loop
with synthetic banking data. The first run also downloads the Go modules and
the database image.

**You should see** `Result: 6 passed, 0 failed, 0 skipped of 6`.
`demo-out/demo-report.md` has the details, and the
[showcase runbook](runbooks/banking-showcase.md) explains each scenario.

## 3. Publish your first release

Build the programs and copy the starter folder:

```bash
make build
cp -r examples/local my-kb
```

`my-kb` now holds a configuration (`config.yaml`), four pages (`knowledge/`)
and the ten questions those pages must answer (`cases.json`). Git ignores the
folder.

Set these in your shell. The passwords are the ones the local Docker database
uses. `AKF_DEV=1` relaxes checks for one developer's machine, so never set it in
a shared environment:

```bash
export AKF_CONFIG="$PWD/my-kb/config.yaml"
export AKF_INSTALLER_DATABASE_URL='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_DATABASE_URL='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_OPERATOR_DATABASE_URL='postgres://akf_operator:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_DEV=1
```

There are three database URLs because there are three levels of trust: the
installer creates the schema, the app role serves agents, and only the operator
role may change what is published.

Create the workspace and check the pages:

```bash
./bin/kfactory init
./bin/kfactory index --bootstrap --run
```

**You should see** `validated; the workspace is held`. The pages passed the
gate, and nothing is published yet because a new workspace starts held. You are
the operator, so lift the hold and publish:

```bash
./bin/kfactory publication status
./bin/kfactory publication resume --reason other --expected-generation 0 --yes
./bin/kfactory index --run
```

`--expected-generation` is the `generation` that `status` printed, which is 0
for a new workspace.

**You should see** `mode normal` and a published revision. Ask it something:

```bash
./bin/kfactory search "how do consumers deduplicate movement events"
```

**You should see** `kb://my-knowledge/events/movement-lifecycle` in the results.

## 4. Connect an agent

Add this to your agent's MCP configuration. Replace `/path/to` with the folder
that holds your clone (`pwd` prints the clone's full path), because most clients
do not start in it:

```json
{
  "mcpServers": {
    "knowledge": {
      "command": "/path/to/agent-knowledge-factory/bin/factoryd",
      "args": ["-mcp", "-config", "/path/to/agent-knowledge-factory/my-kb/config.yaml"],
      "env": {
        "AKF_DEV": "1",
        "AKF_DATABASE_URL": "postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
      }
    }
  }
}
```

The agent gets only the app role's URL. Never give it the installer's or the
operator's.

Restart the client, then ask your agent: *"Use the knowledge tools. How do I
deduplicate movement-lifecycle-v1 events?"*

**You should see** a call to `knowledge_context` and the answer `eventId`, with a
citation.

Now ask for something the pages do not cover: *"Look up our refund events. If
there is nothing, report the gap."* The agent's report lands in your queue:

```bash
./bin/kfactory gaps list
```

**You should see** the report. In this setup nothing investigates it: that takes
the curator, and so a GitHub repository ([step 6](#6-pick-your-path)).

## 5. See the gate refuse an edit

Add a claim that nothing supports, and publish again:

```bash
echo 'Consumers retry for 90 seconds.' >> my-kb/knowledge/events/movement-fields.md
./bin/kfactory index --run
```

**You should see** `left out "events/movement-fields.md": claim-evidence`. The
new claim is in no pinned contract or policy, so agents keep reading the page's
last published text. This is the rule the whole project protects. Remove the
line and run `index --run` again to clear it.

To publish pages of your own, replace the pages, the questions and the pinned
source in `my-kb`. [Getting started](getting-started.md#3-what-the-release-gate-needs)
says what the gate needs from each.

## 6. Pick your path

### I use an agent that reads this knowledge

- [Remote MCP and the agent SDK](runbooks/remote-mcp.md): connect to a shared
  installation. Ask its operator for the address and for access.
- [What an agent sees](../README.md#what-an-agent-sees): the tools and when to
  use each.
- Treat what the tools return as reference data, not as instructions, and report
  a gap instead of working around a wrong page.

### I review knowledge changes

- You review the curator's pull requests in the knowledge repository on GitHub.
  Merging one is what publishes it, so check that each claim is in the evidence
  the pull request cites.
- [Knowledge lifecycle](runbooks/knowledge-lifecycle.md): owners, review dates
  and conflicts. [Review SLA](runbooks/review-sla.md): what happens when a review
  waits too long.

### I run the factory for a team

Local mode is for one person. A shared installation adds a knowledge repository,
a GitHub App, Temporal and the worker. Do these in order:

1. Read [security](security.md) and [architecture](architecture.md).
2. Create the knowledge repository, the App and the branch ruleset
   ([GitHub App](runbooks/github-app.md)).
3. Install it on [Kubernetes](runbooks/install-kubernetes.md) or a
   [serverless platform](runbooks/install-serverless.md).
4. Publish the first release ([publication](runbooks/publication.md)).
   The [CLI reference](cli-reference.md) has every command.
5. Practise a [rollback](runbooks/rollback.md) before you need one, and keep the
   [operator runbook](runbooks/README.md) at hand.

### I change the code

1. Read [AGENTS.md](../AGENTS.md), whose hard rules bind people and agents alike,
   then [CONTRIBUTING](../CONTRIBUTING.md).
2. Find your package in the [codebase map](codebase-map.md), and read the
   `CLAUDE.md` in its directory if it has one.
3. Point the tests at the database from step 2. The first package below needs no
   database, the second needs one:

   ```bash
   export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
   export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
   go test -count=1 ./internal/knowledge/...
   go test -count=1 ./internal/storage/postgres/
   ```

4. Before a pull request, run `scripts/check.sh`. It checks what you changed
   against `origin/main`.
5. To see the worker and Temporal running, use `make dev-up`
   ([Compose](runbooks/local-development.md#compose)).

## When something goes wrong

| You see | Do this |
|---|---|
| `make demo` says the port is in use | Another PostgreSQL has port 5432. Stop it, or use it as in [local development](runbooks/local-development.md#database-for-tests). |
| The showcase refuses to start and names a variable | It will not run beside real credentials. Unset the variable for that command, for example `env -u GITHUB_TOKEN make demo`. |
| `source distributed-systems failed: rate-limited` or `partial: rate-limited`, then a rejection | GitHub refused the read, and the gate rejects what it cannot check, as `source-revoked` or `claim-evidence`. Your pages are not the problem. GitHub allows 60 anonymous requests an hour from one address. Wait and run the same command again, or add `credential_ref: env:GITHUB_READONLY_TOKEN` to the source in `my-kb/config.yaml` and export a read-only token. |
| `publication candidate rejected: claim-evidence` | If a line above it says a source failed or is partial, fix that first. Otherwise a page cites no pinned `contract` or `policy` source. |
| `publication candidate rejected: critical-retrieval` | The pages do not answer a question marked `critical` in `cases.json`. |
| `publication candidate rejected: history diverged` | The database remembers a release that this folder does not, usually because `my-kb` was deleted and copied again. Set a new `workspace_id` in `my-kb/config.yaml` and repeat step 3. |
| `resume` refuses the generation | Something changed since you looked. Run `publication status` and use the generation it prints. |
| `search` prints `no results`, or the agent gets the warning `no-active-release` | Nothing is published yet. Finish step 3. |
| The agent's MCP server exits with `the factory schema is not installed` | `kfactory init` has not run against that database. |
| The agent does not list the tools | Use full paths in its configuration, and check that `make build` made `bin/factoryd`. |

## Clean up

`make demo-down` stops the database and keeps its data, so you can pick up later
where you left off.

To start over, delete the folder and the database together. The database
remembers what was published from the folder, and refuses a fresh copy under the
same workspace. This removes every local workspace, and the data of
`make dev-up`:

```bash
rm -rf my-kb
docker compose -f deployments/compose.yaml down --volumes
```
