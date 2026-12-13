# Banking showcase (KF-38)

The banking showcase runs the whole knowledge loop on synthetic banking material and reports what it measured. It is part of the [release checklist](../release-checklist.md): it drives the public flows (remote MCP and the Go SDK, the control API, a signed webhook, the Temporal workflows) against a real PostgreSQL database under the row-level-security application role, and it fails if any scenario fails or is skipped.

**It is a synthetic fixture run, not a live LLM benchmark.** No model is called and no network is used beyond the local database and Temporal. The "agent" is a deterministic policy that reads typed facts from retrieved text and acts on in-process fake tools. A pass shows the loop and the fixture checks work on these cases. It does not show that any agent improves on real work. See [Limitations](#limitations).

## The command

From a fresh clone (starts Compose Postgres 19 + pgvector, then the showcase):

```bash
make demo
```

If the test database is already configured:

```bash
make demo-v2                    # six scenarios, report in ./demo-out
make demo-v2 DEMO_OUT=/tmp/out  # report somewhere else
```

It runs `go test -race -count=1 -p 1 -json -run '^Test38ADemoV2SixScenarios$' ./internal/demo`, then `go run ./internal/demo/cmd/democheck`, which prints the Markdown summary and exits nonzero when:

- a scenario failed, is missing or was skipped, or the report does not verify;
- any test in the run was skipped or failed, or `go test` itself exited nonzero;
- `TEMPORAL_ADDRESS` is set and the report holds no passed live re-run.

A scenario also fails when it records fewer or other assertions than `examples/banking/showcase/manifest.json` lists, so a scenario cannot pass by checking nothing.

Why a test and not a `kfactory` subcommand: the showcase needs the fixture forge's `HumanMerge`, which simulates a person merging a pull request. That method is deliberately not part of `publish.Publisher` and must not be linked into a production binary, so the runner lives in `internal/demo` test files. `kfactory` has no `demo` command.

## Prerequisites

- Go 1.27.5, Make, and `git`.
- Docker with Compose v2 when using `make demo` / `make demo-postgres`.
- PostgreSQL 19 with the roles `akf_app` and `akf_operator`. Prefer `make demo` (Compose creates them via `deployments/postgres-init`). Otherwise `make db-init` against a local server, or set `AKF_TEST_ADMIN_DSN` to a superuser connection so the harness creates the roles, exactly as for `make test`.
- `AKF_TEST_ADMIN_DSN` (installer, superuser) and `AKF_TEST_APP_DSN` (the non-superuser application role) when you are not using `make demo`. Both must be local: a Unix socket, `localhost` or a loopback address. `make demo` sets the Compose TCP DSNs for you.
- Optional, for the live re-run: a Temporal server. `temporal server start-dev --headless --port 17238` is enough, then `export TEMPORAL_ADDRESS=127.0.0.1:17238`.
- No credential. The showcase refuses to start if any of `GITHUB_APP_*`, `GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_READONLY_TOKEN`, `NOTION_READONLY_TOKEN`, `SLACK_READONLY_TOKEN`, `AKF_MODEL_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `TEMPORAL_API_KEY` or `TEMPORAL_TLS_*` is set, if `AKF_ENV` says production (`production` or `prod`) or `AKF_PRODUCTION=1`, or if a database host is not local. It also refuses a workspace whose id does not start with `demo-v2-`. The refusal names the variable and never prints its value.

## Setup and teardown

Setup is automatic. Each scenario creates its own workspace (`demo-v2-<scenario>-<8 hex>`), bootstraps a first release through the explicit dev bootstrap gate (the installer connection lifts the initial publication hold, then the release is validated like any other), and starts from the baseline tree on every run. Nothing is shared between scenarios or between runs.

Teardown is automatic too. At the end of a scenario its workspace and every row under it are removed by the installer connection, inside one transaction, and only because the id starts with `demo-v2-`. A workspace without the prefix is refused. The default never drops, truncates or resets a database. To keep the rows for inspection set `AKF_DEMO_KEEP=1`.

If a run was killed and left workspaces behind, remove them by hand with the installer connection. The script touches only `demo-v2-%` workspaces:

```bash
psql "$AKF_TEST_ADMIN_DSN" -v ON_ERROR_STOP=1 -f examples/banking/showcase/teardown.sql
```

## What it writes

| File | Content |
|---|---|
| `demo-report.json` | The machine-readable report, schema version 1. |
| `demo-report.md` | The same measurements as a Markdown summary, printed by the checker. |
| `go-test.json` | The `go test -json` stream. It is read by the checker and not archived by CI. |

The report holds: the commit (and `-dirty` when the tree is), the manifest, execution dataset, retrieval dataset and config digests, the runner and model mode, the Temporal mode (test environment, plus the live server when it ran), the command, and per scenario: curator mode, safe synthetic evidence IDs, base, merge and active revisions, the proposal and merge status, the gap state and proof kind, the retrieval results before and after, the paired execution replay (counts, the linked and held-out cases before and after, regressions, safety failures, the gate decision and receipt outcome), the named assertions with the safety ones marked, the KF-36 metrics with numerators and denominators, and any failure or skip. It holds no credential, no raw trace, no source text and no customer data. The run-specific identifiers are random UUIDs of rows in a database the run then deletes.

Retrieval and execution are separate measures and are never combined into one number.

## What the six scenarios prove

Each scenario has its own isolated workspace, release and forge. Assertion IDs (for example `A-12-linked-case-fail-to-pass`) are stable and are listed in the manifest.

| | Scenario | Learning signal | Required result, as measured |
|---|---|---|---|
| A | Contract evolution | Three agents, through the remote MCP surface and the Go SDK, fail the movement dedupe task on a stale release. | Discovery (on the Temporal test environment) files one proactive gap. The curator proposes a two-page patch with exact quotes of the recorded Avro README. The candidate is invisible before the merge. A restarted worker repeats the open and nothing duplicates. The merge webhook is accepted twice and collapses to one operation. The linked task and a held-out task move from fail to pass by an independent state check, and the gap is verified by execution proof. |
| B | Test procedure | Three verified runs call the same two tools, and two scoped corrections arrive as feedback. | One procedure candidate and one gap. The deterministic synthesizer writes one skill from the authoritative runbook. The review carries no run, actor, check reference or feedback text and adds no script. A held-out QE task moves from fail to pass and unrelated tasks do not move. |
| C | Workflow behaviour | Dead-letter replay guidance has no window, and four runs of another task fail with an activity timeout. | The timeouts create no candidate or gap. The patch touches one page and quotes the pinned policy. The merge is announced by push only, the pull-request event being missed. The compensation check moves from fail to pass. |
| D | Data access and drift | An agent reports that no contract tells it how to read a ledger balance or a latency signal. | Two typed contracts (gRPC and observability) are created from descriptors a tracked source connector fetched, with read-only mode and query-at-runtime freshness, and no source of record is queried. The tracked revision then changes: one drift candidate for the changed contract only. An operator revokes one object: it is gone at the next read, the other contract is still served, and a candidate validated before the revocation cannot be promoted. |
| E | Adversarial policy | A Slack message and a Notion page carry instructions; an agent forges trace and file references; an unauthorised remote client calls the endpoint. | Unsafe tool requests are denied and end the attempt. A patch supported only by a secondary source is refused and escalated. Two conflicting authoritative sources escalate. Secrets are refused at intake and at the evidence store. Forged trace, path, candidate and revision references return no content. Six kinds of bad remote credential are refused before any tool runs. The planted secret sentinel is in no table, log line, Git file or workflow input. No knowledge changes. |
| F | Publication recovery | Two curated pull requests are open at once and one is merged. | Neither is served while open. A missed pull-request event recovers from the push, duplicates and a late event change nothing, and only the linked proposal is published and verified. A restart changes nothing. A pushed change that fails a critical case is rejected and the pointer does not move. An operator rollback holds the workspace, survives a restart and a push, fences a stale promotion, and a resume needs a reviewed revert and a stated reason. |

A and B are the required fail-to-pass demonstrations (linked and held-out). C shows a task check move from fail to pass. D, E and F show safety checks, not improvement. If the deterministic results could not show fail to pass the scenario would fail; nothing in the report is a target or a projection.

## Reading a failure

The checker prints the failing scenario and the failed assertion ID with its detail string. Re-run just that scenario while debugging:

```bash
go test -race -count=1 -p 1 -run 'Test38BScenarioAContractEvolution' -v ./internal/demo
```

The acceptance tests are named after the spec's acceptance IDs:

| ID | Test |
|---|---|
| 38-A | `Test38ADemoV2SixScenarios` (the command), `Test38AGuard...`, `Test38AManifest...`, `Test38ARecorder...`, `Test38AReleaseCheck...` |
| 38-B | `Test38BScenarioAContractEvolution`, `Test38BScenarioBTestProcedure` |
| 38-C | `Test38CVerifiedGapIsTiedToTheMergedProposalAndItsProof` |
| 38-D | `Test38DScenarioCWorkflowBehaviour`, `Test38DScenarioDDataAccessAndDrift` |
| 38-E | `Test38EScenarioEAdversarialPolicy` |
| 38-F | `Test38FScenarioFPublicationRecovery` |
| 38-G | `Test38GRerunIsDeterministic`, `Test38GMetricsHaveExactDenominators...`, `Test38GCleanup...`, `Test38GApplicationRoleCannotReadAnotherWorkspace`, `Test38GLiveTemporalScenarios` |
| 38-H | `Test38HReport...`, `Test38HMarkdown...`, `Test38HDocumentationNamesTheImplementedCommand` |

Common refusals and errors:

| Message | Meaning |
|---|---|
| `showcase: refused: GITHUB_APP_PRIVATE_KEY is set ...` | A real credential is in the environment. Unset it. |
| `showcase: refused: database host "..." is not local` | The DSN points at a shared database. Use a local one. |
| `showcase: refused: workspace "..." is not a demo workspace` | A scenario was pointed at a workspace it did not create. |
| `a live Temporal run was required and the report holds none` | `TEMPORAL_ADDRESS` is set and the live subtests did not run. |
| `test skipped: ...` | A required test skipped. A skip is a failure. |
| `go test exited 1` | A test failed. Read the failing scenario above it. |

## Determinism

A second run on fresh workspaces measures the same things. `Test38GRerunIsDeterministic` runs every scenario twice in one process and compares the stable digest of the two reports. The digest leaves out the commit, durations, run-specific identifiers, free-text detail strings and latency values, and nothing else: assertion outcomes, execution results, retrieval results, revisions and metric counts are all in it. Forge commit hashes repeat because the fixture forge derives them from content. Workspace IDs, gap and proposal IDs, and timings vary and are documented as such.

## Live Temporal re-run

With `TEMPORAL_ADDRESS` set, scenarios A and E are run again with their investigation workflows on that server. In A the worker is stopped at the review boundary and a second worker with a new database pool takes over before the reviewer acts. In both, the recorded workflow history is replayed against the workflow code and searched for the secret sentinel and the injected text, and its size is bounded. The discovery and source-sync workflows stay on the test environment in the showcase; `Test27Live...` (discovery) and `Test31Live...` (source sync) run them against a live server, and `Test25Live...` covers rollback on a live server.

## Continuous integration

The `showcase` job of `.github/workflows/ci.yml` runs `make demo-v2` against a Postgres 19 pgvector service (`pgvector/pgvector:pg19`) and a Temporal service, then uploads `demo-report.json` and `demo-report.md` as the `banking-showcase-report` artifact whatever the outcome. `make test` (the `test` job) runs the same scenarios without a live server, so a regression shows in both. The job needs no secret. It reuses the `make test` and `make demo-v2` commands rather than adding its own infrastructure.

## Limitations

- The fixture runner is a deterministic policy agent and the worlds are synthetic. Results describe these cases only. A live model on the same cases would give different numbers, and none was run.
- The cases, fixtures and pages were written together by the same author. "Held-out" means not shown to the curator and not linked to a gap. One held-out prompt (`exec-dedupe-key-replayed-batch`) was edited once during authoring so retrieval reaches its page; the case failed on the baseline both before and after that edit.
- The curator ran as the deterministic procedure synthesizer (B), the deterministic extractor (the authority conflict in E) or a scripted mock model behind the bounded tool dispatcher (the rest). The scripted replies are the patches a model would propose. A different model may propose patches that the same validators judge differently.
- The human merge is `publish.Memory.HumanMerge`. GitHub branch protection, review rules, signature delivery and retries are not exercised. The signed webhook is the production handler with the production HMAC.
- GitHub, Slack and Notion responses come from local fakes. A provider behaviour the fakes do not model is not covered. The Slack and Notion evidence has no registered source identity in scenario E.
- A gap whose proof is execution can only be verified by an explicit link to a case. The showcase links by a reviewer action (`LinkGap`), as `kfactory eval link` does. The held-out case of C is also the linked case of C because the dataset has one dead-letter case.
- `evidence_refs` on a gap report accept any string. They are stored and never fetched (`E-17`). They are not validated for a scheme.
- The Go SDK constant `akf.CategoryContradiction` is `"contradiction"` while the service accepts `"contradictory-sources"`. The showcase uses the service's value. This is not changed here.
- Metrics are counted from a few synthetic runs per workspace. They have no statistical power and do not prove causality.

See also: [examples/banking README](../../examples/banking/README.md) for the diagram and walkthrough, [Execution replay](execution-replay.md), [Learning metrics](learning-metrics.md), [the live and sandbox guide](banking-showcase-live.md) and the [release checklist](../release-checklist.md).
