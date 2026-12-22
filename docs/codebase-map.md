# Codebase map

One line per package, so an agent or a new contributor can find the right place
without searching the tree. The lines come from each package's doc comment
(`go list -f '{{.ImportPath}}: {{.Doc}}' ./...`). When you add, rename or
remove a package, update this file. A `*` marks a directory with its own
`CLAUDE.md`.

## Binaries

| Path | Role |
|---|---|
| `cmd/factoryd` | HTTP control API, stdio MCP and Streamable HTTP MCP. |
| `cmd/factory-worker` | Temporal worker. Registers every workflow and activity in `main.go`. |
| `cmd/kfactory` | Operator CLI. The only home of publication control (hold, rollback, resume, quarantine). |

## Agent and operator surfaces

| Path | Role |
|---|---|
| `internal/api` | HTTP control API. Search and get results are marked untrusted. |
| `internal/api/errcode` | One mapping from gap, feedback and experience errors to API codes, shared by HTTP and MCP. |
| `internal/mcpserver` * | MCP tools for approved knowledge, gap reports and feedback. Read-only for Git. |
| `internal/auth` | Bearer token (static or OIDC) to one workspace and one role. Defines the MCP OAuth scopes. |
| `internal/ratelimit` | Per-actor quota and in-flight bound shared by `/v1` and remote MCP. |
| `internal/workspace` | Binds a process to one workspace. |
| `internal/config` | Process configuration. A leaf: imports no domain or storage package (a test enforces it). |
| `sdk/go/akf` | Go client for the agent surface. |
| `sdk/go/akfsource` | Read-only contract a source connector implements. |

## Curation pipeline

| Path | Role |
|---|---|
| `internal/workflows` * | The Temporal workflow and its activities: gap to investigation to PR. |
| `internal/jobs` | The worker's batch jobs (curation drain, retention, source sync, discovery, re-embed) on a lease-fenced `scheduled_jobs` table (`kfactory jobs list`). |
| `internal/investigation` | Durable investigation queue and operation leases. |
| `internal/curator` * | Turns pinned evidence into a minimal, grounded knowledge edit, or abstains. |
| `internal/model` | Optional chat-completions adapter. |
| `internal/publish` | The forge: the GitHub App client, which opens a pull request and never merges, and `Local`, the read-only folder forge of local mode. |
| `internal/notify` | Signed release notification webhooks from the promotion outbox. Off unless configured. |
| `internal/runtime` | Connects the control API to Temporal and the publisher. Loads configuration (`LoadConfig`) and builds the data-access, lifecycle and retention policies from it. |

## Publication and knowledge

| Path | Role |
|---|---|
| `internal/publication` * | Validates and installs complete Git releases. Leaves out merged changes without evidence. Hold, rollback, quarantine control. |
| `internal/index` | Rebuildable Postgres full-text index from a Git tree. |
| `internal/retrieval` | The one retrieval engine behind search, context and evaluation gates. |
| `internal/embeddings` | Pluggable embedding provider. |
| `internal/governance` | Lifecycle on the database side: claim and conflict scan, review and expiry, withdrawal. |
| `internal/erasure` | Operator-only erasure of a source object or term, its salted-digest ledger and re-apply after restore. |
| `internal/knowledge/okf` | Reads and validates an OKF v0.3 bundle. |
| `internal/knowledge/skills` | Reads Agent Skills directories (scripts are data, never run) and checks the standard work skill. |
| `internal/knowledge/sections` | Splits approved Markdown into stable, citable sections. |
| `internal/knowledge/frontmatter` | YAML frontmatter of a Markdown file. |
| `internal/knowledge/claims` | Typed claims and the explicit conflict rule. |
| `internal/knowledge/graph` | Pure derivation of knowledge edges (links, supersession, shared entities) from the approved tree. |
| `internal/knowledge/lifecycle` | Pure lifecycle metadata, authority policy and serving window. |
| `internal/knowledge/dataaccess` | Structured data-access contracts. |
| `internal/knowledge/importer` | Offline bulk import of local Markdown, HTML, text, docx and PDF into draft OKF concepts (`kfactory import`). |
| `internal/knowledge/textextract` | Bounded HTML, docx and PDF text extraction shared by SharePoint and the importer. |
| `internal/domain` | Pure types and invariants. |

## Evidence sources

| Path | Role |
|---|---|
| `internal/ingestion` * | Provider-neutral connector contract. |
| `internal/ingestion/safehttp` | The only outbound HTTP path of the connectors. |
| `internal/ingestion/{github,notion,slack,sharepoint}` | Allowlisted connectors. |
| `internal/sources` | Source registry, the single permission state, and the stored versions the release gate and investigations read as evidence. |
| `internal/secretref` | The one resolver for secret references (`env:`, `oauth:`, `file:`) and the redacting `Secret` type. |
| `internal/traces` | Imports sanitized agent traces. |

## Learning and evaluation

| Path | Role |
|---|---|
| `internal/gaps` | Gap reports. |
| `internal/experience` | Experience event ingestion, the run reducer, and the only read API over the experience tables. |
| `internal/feedback` | Human feedback classification. |
| `internal/learning` | Ranked learning hypotheses from sanitized experience. |
| `internal/learning/{discovery,procedure,steering}` | Candidate detector, procedure mining, steering mining. |
| `internal/learning/learningtest` | Deterministic experience fixtures for the learning detectors (tests only). |
| `internal/evaluations` | Scores knowledge against golden cases. |
| `internal/evaluations/replay` | Execution replay and comparative evaluation; strategy ablation over one release (ADR 0029); advisory keep decision (sign test). |
| `internal/metrics/learning` | Learning effectiveness report. |
| `internal/metrics/learning/metricstest` | Loads the synthetic learning-metrics fixture into a workspace (tests only). |
| `internal/reviewview` | Typed proposal, evaluation, gap and evidence summaries for the review API. |

## Platform

| Path | Role |
|---|---|
| `internal/storage/postgres` | Operational state, RLS and the migration runner. |
| `migrations` * | Embedded SQL schema, applied in order and checksummed. |
| `internal/audit` | Hash-chained, append-only audit records. |
| `internal/policy` | Input gates that need no database (secret redaction). |
| `internal/otelx`, `internal/metrics/telemetry` | OTLP export and Prometheus counters. |
| `internal/cliutil` | Process lifecycle shared by factoryd and factory-worker: the signal context, failure after startup, the supervisor that restarts a background loop after a panic, and the bounded join of background goroutines. |
| `internal/buildinfo` | Release version. |
| `internal/testutil` | Test Postgres (installer, app and operator DSNs) and the Temporal test helper. |
| `internal/testutil/apicontract` | Checks every HTTP exchange of a test against `schemas/openapi.yaml`: status, answer fields, query parameters and accepted bodies. |
| `internal/testutil/fakeissuer` | In-process OAuth issuer for tests: serves a JWKS and signs access tokens. |

## Fixtures, demo and docs

| Path | Role |
|---|---|
| `examples/banking` * | Banking fixture knowledge, corpora and recorded evidence. Synthetic data only. |
| `examples/local` | Local-mode starter that the onboarding and getting started guides copy: configuration, pages and golden cases. `TestLocalStarterPublishes` puts it through the release gate. |
| `examples/sdk` | Minimal agent built on the SDK. |
| `internal/demo` | Banking learning-cycle and showcase tests (`make demo-v2`). |
| `internal/demo/showcase` | Data side of the banking showcase: scenario manifest, run report and safety guard. |
| `internal/demo/cmd/democheck` | Checks the showcase report that `make demo-v2` writes. |
| `schemas` | JSON schemas and examples, and `openapi.yaml` for the `/v1` HTTP API. |
| `docs/adr`, `docs/runbooks` | Design decisions and operating procedures. |
| `site` | Separate Go module that renders the Markdown docs into the editorial GitHub Pages site (`make site`). |
| `deployments` | Compose file, Dockerfile, Helm chart (`deployments/helm/akf`, with CI render values in `ci/` and a checked copy of the alert rules in `files/`), Prometheus alert rules (`deployments/monitoring`) and the kind end-to-end test (`deployments/kind`). |
| `.github` | CI, security, sandbox, release and Pages workflows, the deadcode allowlist, and issue and pull request templates. |
| `scripts` | `check.sh` (the pre-pull-request checks, scoped to what changed) and `db-init.sh` (`make db-init`). |
| `.claude` | Claude Code project settings: deny rules, the gofmt and Stop hooks, the `verify` and `release` skills and the `reviewer` subagent. `REVIEW.md` at the root is the review guide it uses. |
