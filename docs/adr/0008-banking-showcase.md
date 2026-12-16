# ADR 0008: The V2 banking showcase is a test-owned, synthetic release gate

**Status:** Accepted  
**Date:** 2026-12-01  
**Extends:** [ADR 0003](0003-security-boundary.md)

## Context

The release gate, publication control, experience ingestion, discovery, the curator, feedback, procedure mining, connectors, data access, lifecycle, section retrieval, execution replay, learning metrics and remote MCP each have acceptance tests, but nothing exercised them together the way an operator would: gaps discovered from agent runs, a curator proposal, a human merge, a safe release, an execution replay, a rollback and a metrics report. The banking showcase needs one reproducible demonstration that proves measured fixture improvement without a live model, a real forge or customer data, and that cannot be mistaken for a capability of the product.

## Decision

1. **One primary command, `make demo-v2`.** It runs a Go test, `Test38ADemoV2SixScenarios`, and then a checker, `internal/demo/cmd/democheck`. There is no `kfactory demo` subcommand. The simulated human merge (`publish.Memory.HumanMerge`) is a method of the in-memory fixture forge and is not part of `publish.Publisher`. A `kfactory` subcommand would link it into a production binary. A test cannot be shipped, so the runner stays in `internal/demo` test files. This is the rule of the V2 contract (section 9, "Fixture versus production") applied literally.
2. **Public flows, real storage.** The harness reaches the factory through the Go SDK over the remote MCP endpoint, the control API, the signed webhook handler and Temporal workflows (the test environment, and a live server when `TEMPORAL_ADDRESS` is set), against PostgreSQL under the non-superuser role with forced row-level security. It does not inject a proposal, a release row or a merge link. The installer connection is used for setup, to lift the initial hold of a brand-new workspace (the dev bootstrap gate), and for teardown only.
3. **Isolation and teardown.** Each scenario has its own workspace named `demo-v2-<scenario>-<hex>`. The run refuses a workspace without that prefix, a non-local database, a production marker and any real credential variable. Teardown deletes only the rows of workspaces with the prefix, in one installer transaction. The default never drops, truncates or resets a database.
4. **Real measurements, no targets.** Every number in `demo-report.json` is read from rows a scenario left (counts, gap and proof state, merge links, replay receipts, learning metrics) or from the replay receipt the release gate decided on. A scenario must record exactly the assertion IDs the manifest lists, so it cannot pass by checking nothing. If the deterministic results could not show a fail to pass move, the scenario fails: no check is weakened and no figure is invented.
5. **Retrieval and execution stay apart.** The report lists retrieval before and after (which pages come back) separately from the paired execution replay (whether the fixture task completes). They are never combined into one score.
6. **Labelled synthetic everywhere.** The report, its Markdown, the README and the runbook say it is a synthetic fixture run, not a live LLM benchmark, and list the limits.
7. **Reuse.** The CI job calls `make demo-v2`, the same `go test` and the existing Postgres and Temporal service containers. It adds one job and one artifact upload. It adds no dependency, no migration (number 021 stays reserved for remote MCP and 022 is learning metrics's) and no production code path except one additive replay fixture (`event-verification`).
8. **The additive replay fixture.** Scenario B needs a QE task whose outcome depends on a skill's two steps, so `internal/evaluations/replay/fixtures.go` gains `event-verification`. It changes no existing fixture and no existing dataset digest, and the library version label is unchanged. The showcase dataset adds three cases to the 16 shipped ones and is a separate file.

## Consequences

- A person reading a showcase report sees what the loop measured on synthetic cases and the explicit list of what it did not test. It is not evidence about any model.
- The harness can only be run where the test database and, optionally, a Temporal server are available. A developer without them uses the existing unit tests.
- Real GitHub semantics (branch protection, review rules, delivery guarantees) are covered only by the optional, separately documented sandbox, which is not run by any gate.
- The scenario code is large and lives in test files. A change to a production interface the showcase uses fails the showcase, which is the intent.

## Alternatives considered

- **A `kfactory demo` command.** Rejected: it would ship the merge simulation in a production binary, and the command would need its own database and Temporal wiring.
- **A shell script around `go test`.** Rejected: the skip and failure rules are better enforced by a small Go checker that reads the test stream and the report, and it runs on the same platforms as the tests.
- **Seeding the database with rows directly.** Rejected: it would test the harness, not the factory, and would hide a change to the real write paths.
