# Banking fixture

This directory is the factory's demo of the movement-lifecycle contract. It is not part of `github.com/dipjyotimetia/distributed-systems`, and nothing here is applied to that repository.

The read-only source adapter pins `distributed-systems` at `8e6680d683ac728f0f089bd60e4a96576ab4ed45`. Tests replay recorded GitHub HTTP responses for:

- `contracts/avro/README.md`, which says external consumers of `movement-lifecycle-v1` deduplicate by `eventId`
- `contracts/avro/movement-lifecycle-event.avsc`, which defines the `eventId` field

`fixture-knowledge/` is an OKF v0.3 bundle plus an Agent Skill. The lifecycle concept and the `movement-event-dedupe` skill intentionally say consumers deduplicate by `movementId`. The Avro contract says `eventId`. `scripts/noop.sh` is inventoried and must not be executed. Validate with:

```bash
go run ./cmd/kfactory validate examples/banking/fixture-knowledge
```

Import the [synthetic trace](tests/trace.json) using the example run-to-owner
binding, then put the returned ID in a gap with `agent_run_id: run-qe-1`.

```bash
kfactory traces import --config examples/banking/config.yaml \
  --file examples/banking/tests/trace.json --run-id run-qe-1
```

See the [trace import runbook](../../docs/runbooks/traces.md)
for actor setup and live demo verification.

## Procedure mining fixtures

`experience/procedure-runs.json` holds three synthetic runs of an `event-verification` task for test-data preparation and event verification. Each reports two allowed tools and an independent check reference, and one reports a tool by its alias. `evidence/event-verification-runbook.md` is the recorded, reviewer-owned authoritative source that states both steps. Nothing here is applied to `distributed-systems`. `go test ./internal/demo -run Test30` runs them through discovery, the bounded curator, the in-memory forge and publication. See [Procedure mining](../../docs/runbooks/procedure-mining.md).

## Graph demo

`graph-knowledge/` is a bundle written for the knowledge graph: 20 pages (one is a data-access contract) and a skill that link to each other in every way the graph has to read (contents lists, headings, reference links, a replaced page, links in code, two hops, a shared entity) and hold one open conflict. [`tests/graph-cases.json`](tests/graph-cases.json) lists every edge and what an agent must read for 13 questions.

```bash
make demo-graph    # needs the same database as make demo-v2
```

It publishes the bundle into a test workspace, prints each question with the sections the agent gets and the link that brought them, and fails if one is wrong. Graph expansion is off by default; see [ADR 0024](../../docs/adr/0024-graph-expansion-retrieval.md).

## Banking showcase

`examples/banking/showcase/` and `make demo-v2` run the whole loop on synthetic banking material and report what they measured. **It is a synthetic fixture run, not a live LLM benchmark.** The "agent" is a deterministic policy on in-process fake tools, no model is called, and every contract, message, page and case here is invented. Nothing is applied to `distributed-systems`, and no real customer or payment data exists.

```bash
make demo                        # Compose Postgres, then the showcase
# Or, with a database you already run:
export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
make demo-v2                     # writes demo-out/demo-report.json and demo-out/demo-report.md
```

It needs a local PostgreSQL 19 with pgvector and nothing else; it refuses a real credential, a non-local database or a workspace it did not create. Prerequisites, setup and teardown, the exit conditions, expected output and errors are in the [showcase runbook](../../docs/runbooks/banking-showcase.md). The optional live model and GitHub sandbox guide is separate and was not run: [live guide](../../docs/runbooks/banking-showcase-live.md).

### What is in the directory

| Path | Content |
|---|---|
| `showcase/manifest.json` | The versioned scenario manifest: per scenario the fixture version, source revisions, initial release (reviewed corpus plus the stale pages the scenario starts with), signals, expected decision, reviewer action, task cases and the assertion IDs it must record. |
| `showcase/execution-cases.json` | The execution dataset: the 16 shipped execution replay cases unchanged plus three (`exec-dedupe-key-replayed-batch`, `exec-event-verification`, `exec-event-verification-heldout`). |
| `showcase/retrieval-cases.json` | The 20 retrieval cases for the same corpus. |
| `showcase/evidence/` | Recorded evidence: a dead-letter policy and the owner descriptors for a gRPC contract (two revisions) and an observability contract. |
| `showcase/teardown.sql` | Removes the `demo-v2-` workspaces a killed run left behind. |
| `tests/execution-corpus/` | The pages: `common`, `stale` and `reviewed` (shared with execution replay). The scenario's initial release is `reviewed` with named pages taken from `stale`. `relational/` holds the hub pages of the strategy ablation's relational cases (`tests/execution-relational-cases.json`, [ADR 0029](../../docs/adr/0029-strategy-ablation-on-task-outcomes.md)); no showcase scenario or release gate reads it. `graph/` does the same for `tests/execution-graph-cases.json`. |
| `../../internal/demo/showcase_*_test.go` | The scenario code. It lives in test files because the simulated human merge must never be linked into a production binary. |

### Architecture of the showcase

```mermaid
flowchart LR
  subgraph agents["Synthetic agents"]
    A1["Go SDK / remote MCP<br/>(fake OAuth issuer)"]
    A2["REST control API<br/>(static test tokens)"]
  end
  subgraph factory["Factory under test (production code)"]
    EX["experience + feedback + gap intake"]
    DISC["discovery and procedure mining<br/>(Temporal test env / live server)"]
    CUR["bounded curator<br/>(deterministic or scripted mock model)"]
    GATE["publication gate<br/>retrieval + execution replay"]
    PUB["publication service<br/>(release pointer, hold, rollback)"]
    IDX["search index and retrieval<br/>(active release only)"]
    MET["learning metrics"]
  end
  subgraph fixtures["Test-only fixtures"]
    FORGE["in-memory forge<br/>HumanMerge = the reviewer"]
    SRC["fake GitHub / Slack / Notion"]
    WH["signed webhook (production HMAC)"]
  end
  PG[("PostgreSQL 19<br/>app role, forced RLS")]
  A1 --> EX
  A2 --> EX
  EX --> DISC --> CUR
  SRC --> CUR
  CUR -->|"opens PR, never merges"| FORGE
  FORGE -->|"person merges"| WH --> PUB
  CUR --> GATE --> PUB --> IDX
  IDX --> A1
  EX --- PG
  PUB --- PG
  GATE --- PG
  MET --- PG
```

The only parts that are not production code are the "Test-only fixtures" box (the forge, the fakes and the harness that plays the reviewer). The harness reaches the factory through the same surfaces an agent or a webhook would.

### Sequence walkthrough (scenario A)

```mermaid
sequenceDiagram
  autonumber
  participant Agent as Agent (SDK, remote MCP)
  participant API as Factory (MCP, REST, workflows)
  participant DB as PostgreSQL (RLS)
  participant Cur as Curator (scripted mock model)
  participant Forge as Fixture forge
  participant Person as Reviewer (HumanMerge)
  participant Gate as Publication gate (retrieval + replay)
  Agent->>API: context("deduplicate movement events")
  API->>DB: read active release (stale: movementId)
  Agent->>API: events: tool failed (knowledge_stale), run failed (x3)
  API->>DB: experience events, run summaries
  API->>API: discovery workflow: 3 distinct failed runs
  API->>DB: candidate, gap (detector), queued attempt
  Person->>API: link the gap to its proof case (kfactory eval link)
  API->>Cur: investigate attempt (pinned evidence, budgets)
  Cur->>API: propose_patch (two hunks, exact quotes of the Avro README)
  API->>Gate: evaluate private candidate vs pinned baseline
  Gate-->>API: receipt (retrieval + execution replay)
  API->>Forge: open pull request (no merge capability)
  Note over API,DB: Active release is unchanged, candidate not searchable
  Person->>Forge: review and merge
  Forge->>API: signed webhook (twice: collapses to one operation)
  API->>Gate: re-evaluate the merged tree and the stored claims
  Gate->>DB: promote: pointer, generation, release, receipt, merge link
  API->>DB: gap -> published -> verified (execution proof bound to the comparison)
  Agent->>API: context(...) now serves eventId
```

### Manual reviewer actions the showcase simulates

| When | Who in production | What the harness does |
|---|---|---|
| Reading the pull request | A reviewer | Checks that the open PR is invisible to search and to the pointer. |
| Linking a gap to the case that proves it | A reviewer, `kfactory eval link` | `LinkGap`. Nothing is matched on the words of a gap or case. |
| Merging | A person in GitHub | `publish.Memory.HumanMerge`. It exists only on the fixture forge. |
| Announcing the merge | GitHub | A signed `pull_request` or `push` delivery to the production webhook handler. |
| Rolling back, resuming | The operator, `kfactory publication` | `publication.Control` with the operator role connection and a stated reason. |

### Rollback and recovery (scenario F)

1. Two curated pull requests are open. One is merged. The merge is announced by a signed push; the pull-request event arrives later, twice, and changes nothing.
2. A pushed change that breaks a critical retrieval case is rejected by the gate. The pointer does not move.
3. The operator rolls back to the earlier validated release with quarantine. The workspace is held, the generation advances, and the rolled-back release no longer proves its gap.
4. A worker restart and a new push leave the hold in place. A candidate evaluated before the rollback cannot be promoted.
5. Resume is refused without a reason, and refused while the head still holds the quarantined content. A reviewed revert plus a stated reason resumes, and the revert is validated like any release.

Measured results, assertions and limitations of the last run are in `demo-out/demo-report.md`. Do not copy figures from a document into a claim: re-run the command.
