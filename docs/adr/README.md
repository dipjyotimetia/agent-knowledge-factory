# Architecture decision records

Each record states one decision, its context and its consequences. A record is
not rewritten when a later change overrides it. A later record amends or
supersedes it, or an `Update` section at the end says what no longer applies.
Read the update sections before you rely on a migration number or an upgrade
step: migrations 001 to 038 were squashed into the eight baseline files under
`migrations/`. Numbers without a file were not used.

| ADR | Decision | Amended by |
|---|---|---|
| [0001](0001-scope.md) | Scope and source-of-truth boundary | |
| [0002](0002-knowledge-storage.md) | Knowledge storage: Git for approved knowledge, PostgreSQL for state and index | 0011, 0022 |
| [0003](0003-security-boundary.md) | Security boundary | 0009 |
| [0004](0004-search.md) | Search | 0006 |
| [0005](0005-orchestration.md) | Orchestration | |
| [0006](0006-retrieval-sections-and-vector.md) | Section retrieval, context assembly and the optional vector path | 0011, 0018 |
| [0007](0007-streamable-http-mcp.md) | Remote MCP over Streamable HTTP and the agent SDK | |
| [0008](0008-banking-showcase.md) | The banking showcase is a test-owned, synthetic release gate | |
| [0009](0009-non-skill-auto-merge.md) | Non-skill memory may auto-merge; skills stay human-signed | |
| [0010](0010-connector-sdk.md) | Connector SDK and source ACL tags | 0014 |
| [0011](0011-production-embeddings-and-process-binding.md) | Production embeddings, one process per workspace, and OTLP | 0018, 0022 |
| [0012](0012-audit-integrity.md) | Keyed, versioned audit chain with external checkpoints | |
| [0013](0013-control-api-identity.md) | Control API identity, route policy and per-actor limits | |
| [0014](0014-tagged-objects-restricted-by-default.md) | Tagged source objects are restricted by default | |
| [0016](0016-retention-pruning-legal-hold-erasure.md) | Release pruning, per-class retention, legal hold and erasure | |
| [0018](0018-snapshot-reads-and-stored-match-vectors.md) | Snapshot reads, stored match vectors and the text-search configuration | 0022 |
| [0021](0021-bulk-import.md) | Bulk import is an offline operator converter that writes drafts | |
| [0022](0022-postgresql-19-and-ann-recall.md) | PostgreSQL 19, the short-pool fallback and the ANN cut | |
| [0023](0023-simplification-within-the-hard-rules.md) | Simplification within the hard rules instead of the five deferred redesigns (Temporal part implemented by 0027) | |
| [0024](0024-graph-expansion-retrieval.md) | Graph expansion over the approved release for context assembly (accepted; off by default) | |
| [0025](0025-external-knowledge-factory-design-gaps.md) | Adopt selected gaps from an external knowledge-factory design (credited inside); reject LangSmith, full-chat reader, personal dreaming, Yokoten (accepted for flag, finding kinds, standard work and keep statistics; judged-replay wiring proposed) | |
| [0026](0026-harness-calibration.md) | Calibrate the curator harness to current models: budgets, resource signal, batched reads, specific errors, environment problems, Claude provider, harness eval | |
| [0027](0027-simpler-runtime-for-v0.1.md) | A simpler runtime for v0.1: batch jobs on a lease-fenced table instead of Temporal schedules, local mode with no GitHub App, PostgreSQL 17 to 19, advisory features removed | |
| [0028](0028-agent-and-newcomer-experience.md) | Agent and newcomer experience: stdio MCP without migration or HTTP, no-active-release warning, local gaps marked not run, underscore tool names, server-side defaults, field-naming errors, compact results, group-admitted agents (accepted; middle tier proposed) | |
| [0029](0029-strategy-ablation-on-task-outcomes.md) | Strategy ablation on task outcomes (no knowledge, context, context with graph expansion) over one release; keep statistics restored; relational execution cases; verdicts on issue #132 (accepted; advisory, no default changes) | |
| [0030](0030-stored-evidence-and-withheld-changes.md) | The release gate reads stored source versions, leaves out a merged change it cannot prove and releases the rest; tracked sources supply evidence; source sync without Temporal; one claim shape | |

To add a record, take the next free number, copy the headings of a recent
record (Status, Date, Context, Decision, Consequences) and add a row here.
