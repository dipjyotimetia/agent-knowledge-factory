# Agent Knowledge Factory

Agent Knowledge Factory helps coding and testing agents retrieve approved knowledge and report gaps. A curator turns evidence-backed findings into proposed changes. A human reviews and merges the pull request in GitHub, and the factory indexes the approved revision for future retrieval.

## Architecture

```mermaid
flowchart LR
    Agent["Coding or testing agent"] -->|stdio MCP| API["factoryd<br/>HTTP API and optional MCP"]
    Operator["Operator"] -->|Bearer-authenticated HTTP| API
    Operator --> CLI["kfactory CLI"]
    CLI -->|Start curation| Temporal["Temporal"]
    CLI -->|Workspace operations| DB[("PostgreSQL 18<br/>Workspace state and search index")]
    API -->|Start or signal curation| Temporal
    API -->|Store gaps and retrieve knowledge| DB
    Temporal -->|Dispatch workflow and activity tasks| Worker["factory-worker<br/>Curation, validation and indexing"]
    Worker -->|Read allowlisted evidence| Sources["GitHub, Notion and Slack sources"]
    Worker -->|Open gated PR and read default-branch head| Git["GitHub knowledge repository<br/>Approved Git history"]
    Reviewer["Human reviewer"] -->|Review and merge| Git
    Git -->|Signed PR and push webhooks| API
    Worker -->|Stage and promote revisions| DB
```

An unstamped binary reports version `dev`. A release tag stamps that tag into the binaries and the container image. See [upgrade notes](docs/upgrade-review-fixes.md).

Git holds the approved OKF concepts, Agent Skills, and data-access pages. PostgreSQL holds operational state and a rebuildable search index. Default retrieval reads the workspace's published revision, so changes in open pull requests stay out of agent search results. The banking repository, `dipjyotimetia/distributed-systems`, is a read-only evidence source.

See the [architecture guide](docs/architecture.md) for the knowledge lifecycle, publication gates, and interactive Archify diagram.

## Quick start

With Docker running, start the local stack and check the HTTP service.

```bash
make dev-up
curl --fail --silent --show-error http://localhost:8080/healthz
```

The stack starts `factoryd`, `factory-worker`, Temporal, and the databases. Temporal UI is at <http://localhost:8088>. See the [local development runbook](docs/runbooks/local-development.md) to initialize the workspace, attach an MCP client, and stop the stack.

For local builds and tests, the repository uses Go 1.27.4 in CI, PostgreSQL 18 for integration tests, and golangci-lint v2.15.0 for linting. After configuring the test database as described in the runbook, run `make test`. Use `make build` to build the three binaries into `bin/`.

## Banking demo

With the test database configured, run the learning-cycle integration test.

```bash
go test ./internal/demo -run '^TestBankingLearningCycle$' -count=1
```

Two agents report stale movement-event deduplication guidance, and the second report is linked as a duplicate. `InvestigateGapWorkflowV2` runs the bounded curator, which grounds its edit in a recorded Avro contract and proposes changing the key from `movementId` to `eventId`. The test simulates a human merge, confirms search sees the correction only after the publication service publishes it, checks targeted retrieval improvement with no critical regression, and then uses an operator rollback to restore the original revision. The test uses PostgreSQL and runs with recorded evidence, an in-memory publisher, and Temporal's test environment.

### V2 showcase

`make demo-v2` runs six synthetic scenarios (contract evolution, a mined test procedure, workflow behaviour, data access and drift, adversarial policy, publication recovery) through the public flows against PostgreSQL under the RLS application role, and writes `demo-out/demo-report.json` and a Markdown summary of what it measured. It needs no credential and no network. It is a synthetic fixture run, not a live LLM benchmark. See the [showcase runbook](docs/runbooks/banking-showcase.md), the [banking README](examples/banking/README.md) for the diagram and walkthrough, and the [V2 release checklist](docs/release-checklist-v2.md).

## Documentation

- [Operations guide](docs/operations-guide.md) for environment variables, workspace setup, CLI commands, and HTTP endpoints.
- [Security](docs/security.md) and the [GitHub App runbook](docs/runbooks/github-app.md) before configuring a live knowledge repository or credentials.
- [Architecture decisions](docs/adr/), and [evaluation](docs/evaluation.md) for design context and coverage. The `specs/` directory holds the historical KF-01 to KF-38 implementation specs.
- [Banking showcase runbook](docs/runbooks/banking-showcase.md) and the [V2 release checklist](docs/release-checklist-v2.md).

Licensed under [Apache-2.0](LICENSE).
