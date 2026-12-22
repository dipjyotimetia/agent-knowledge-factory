# Architecture

Agent Knowledge Factory maintains the knowledge that coding and testing agents retrieve. Agents report gaps, the curator proposes evidence-backed edits, and humans review and merge those edits in a separate GitHub knowledge repository. Publication makes an approved Git revision available to agent search.

[Interactive architecture diagram](diagrams/architecture.html) · [Archify source](diagrams/architecture.json)

Open the HTML file from a checkout in a browser. GitHub displays the file as source, and the [README Mermaid overview](../README.md#architecture) renders inline on GitHub. The Archify source covers the main edges: it adds the Streamable HTTP MCP edge, SharePoint and the signed source webhooks, the operator-only publication control path and the opt-in model and embedding providers. The generated HTML predates those edges until it is regenerated with the command at the end of this guide. The Mermaid overview already shows them, and also the `kfactory curate` signal from the CLI to Temporal, which the Archify source does not draw.

## System at a glance

```mermaid
flowchart TB
    Agent["Coding or testing agent<br/>MCP or Go SDK"]
    Reviewer["Human reviewer"]
    Operator["Operator"]
    API["factoryd<br/>HTTP API and MCP"]
    CLI["kfactory<br/>operator CLI"]
    Temporal["Temporal<br/>investigation workflow"]
    Worker["factory-worker<br/>investigate, gate, publish"]
    DB[("PostgreSQL 17–19, RLS<br/>state and search index")]
    Git["GitHub knowledge repo<br/>approved history"]
    Sources["Evidence sources<br/>GitHub, Notion, Slack, SharePoint"]
    Providers["Model and embedding APIs"]

    Agent -->|"search, gaps, experience"| API
    Operator --> CLI
    API -->|"akf_app"| DB
    API -->|"start, signal"| Temporal
    CLI -->|"akf_operator: hold, rollback"| DB
    CLI -->|"curate"| Temporal
    Temporal --> Worker
    Worker -->|"stage, gate, promote"| DB
    Worker -->|"read allowlisted"| Sources
    Worker -->|"open pull request"| Git
    Worker -.->|"opt-in"| Providers
    Reviewer -->|"merge"| Git
    Git -->|"signed webhook"| API
```

Solid edges are always on; dashed edges are opt-in. Agents only read the active release of their workspace. The worker can open a pull request but never merges a skill, and only an operator on the local CLI can move the published pointer.

## Runtime and data ownership

| Component | Responsibility |
|---|---|
| [`factoryd`](../cmd/factoryd/main.go) | Runs the HTTP control API and, with `-mcp`, serves workspace-bound MCP on stdio in the same process. `-mcp` requires `workspace.workspace_id` and the database (`AKF_DATABASE_URL`). With `mcp.http.enabled` it also mounts the stateless Streamable HTTP MCP endpoint `/mcp` and its protected resource metadata on the same HTTP server (remote MCP). The HTTP API offers bearer-authenticated search and operations, a read-only review view, and signed GitHub and per-source webhook endpoints. |
| [`kfactory`](../cmd/kfactory/main.go) | Provides operator commands for workspace initialization, validation, indexing, gap intake, curation, experience and feedback, learning, evaluation and replay, metrics, audit verification, retention and export, and publication requests. Publication control (`kfactory publication hold|rollback|resume|quarantine|clear-quarantine`) is operator-only and exists only here, under the `akf_operator` database role. The HTTP surface is `factoryd`, not `kfactory`. |
| [Temporal and `factory-worker`](../cmd/factory-worker/main.go) | Temporal keeps the durable state of `InvestigateGapWorkflow`, the one workflow, which can wait days for a reviewer; the worker registers it on a workspace-scoped queue. Worker loops dispatch queued starts, reconcile merged pull requests and process the publication queue. The batch jobs (curation drain, retention, source sync, learning discovery, re-embedding) run in the worker from the lease-fenced `scheduled_jobs` table ([`internal/jobs`](../internal/jobs/jobs.go), [ADR 0027](adr/0027-simpler-runtime-for-v0.1.md)). Workflow code orchestrates activities and waits for signals. Model and HTTP calls run only in activities or in a job that holds its lease. |
| [PostgreSQL 17 to 19](../migrations/) | Holds workspace-scoped gaps, proposals, audit events, evidence and source snapshots, evaluation and replay receipts, experience events and run summaries, feedback, learning candidates, and the rebuildable search index. Row-level security confines the `akf_app` role to one workspace. Publication control uses the separate `akf_operator` role. The workspace's `published_sha` selects the default revision. The factory database and Temporal's backing database are separate in [Compose](../deployments/compose.yaml). |
| [GitHub knowledge repository](runbooks/github-app.md) | Holds the approved Git history for OKF v0.3 concepts, Agent Skills, and data-access pages. The scoped GitHub App writes proposal branches and opens PRs. Humans merge through GitHub under the configured branch protection. A skill is never auto-merged. Non-skill auto-merge is opt-in, off by default and pinned to the evaluated head ([ADR 0009](adr/0009-non-skill-auto-merge.md)). |
| [Evidence sources](runbooks/sources.md) | GitHub, Notion, Slack and SharePoint are read through one connector contract and one hardened transport. Each source may post a signed webhook to `POST /v1/sources/{id}/events`, which only enqueues a sync. |
| Model and embedding providers | Optional OpenAI-compatible endpoints. The worker calls the model for the bounded curator only when `curation.model.enabled` is set, and factoryd and the worker call an embedding provider only for the opt-in vector modes. |

The banking evidence repository is separate from the knowledge repository. The [GitHub source adapter](../internal/ingestion/github/adapter.go) reads allowlisted paths at a pinned commit, and in tracked mode follows a ref by immutable SHA. Optional [Notion](../internal/ingestion/notion/connector.go), Slack and [SharePoint](../internal/ingestion/sharepoint/) connectors supply secondary evidence. Every connector implements one `SourceConnector` contract and one hardened [transport](../internal/ingestion/safehttp/safehttp.go). Agent Skill scripts are indexed as untrusted bytes.

## Knowledge maintenance loop

```mermaid
sequenceDiagram
    autonumber
    actor Agent
    participant API as factoryd
    participant DB as PostgreSQL
    participant W as Temporal and worker
    participant C as Curator
    participant GH as GitHub
    actor Reviewer

    Agent->>API: search (active release)
    API->>DB: read index
    Agent->>API: report gap
    API->>DB: validate, dedupe, audit, queue
    DB-->>W: dispatch investigation
    W->>C: prepare (pinned and stored evidence)
    alt grounded edit
        C-->>W: proposal
        W->>W: validate, regression check
        W->>GH: open pull request
        Reviewer->>GH: merge
        GH-->>API: signed webhook
        API->>DB: queue publication
        W->>DB: gate and promote
        Agent->>API: search sees the fix
    else not enough evidence
        C-->>W: abstain
        W->>DB: insufficient-evidence
    end
```

1. **Retrieve and report.** MCP search and get use the workspace index. Default search returns approved, stable items at the published revision. PostgreSQL full-text search is the default. `SEARCH_MODE=sections` ranks citable sections, and `knowledge_context` assembles a bounded, cited bundle of whole sections for the active release (section retrieval). `retrieval.Public` is the only retrieval capability an HTTP or MCP surface holds. The release gate reads a private candidate and the pinned baseline through `retrieval.EvaluationSource` with the same engine and configuration. `SEARCH_MODE=vector` is an opt-in fusion with cached embeddings and needs an operator-built provider. See [Retrieval](runbooks/retrieval.md). MCP or `kfactory gaps report` accepts a gap, validates it, applies idempotency and deduplication, and audits the result. Secret-bearing reports are rejected with a redacted audit record. Intake and scheduled drain enqueue the same canonical investigation attempt. [Index](../internal/index/index.go) · [Retrieval](../internal/retrieval/engine.go) · [Gap service](../internal/gaps/service.go)
2. **Prepare a proposal.** `InvestigateGapWorkflow` carries workspace, gap, attempt, release and policy IDs. Its activities read the pinned release tree and attempt-specific evidence and feedback. The evidence is every pinned source at its commit and up to ten stored documents of the tracked sources that the gap is about. The curator runs configured deterministic extractors first, then, only if the workspace enabled a model, a bounded investigation (see below). An actionable proposal needs claims grounded in exact evidence spans before it can reach review. [Workflow](../internal/workflows/investigate.go) · [Curator](../internal/curator/investigate.go)
3. **Validate and request review.** The worker validates the proposed OKF bundle, Agent Skills (including the mined-skill rules for `procedure-mining` skills) and data-access contracts. It checks the configured evaluation suite for critical retrieval regressions before opening a PR; publication rejects a missing suite. The workflow waits for review. A PR head update triggers revalidation, and closing without a merge rejects the proposal. The worker observes the exact persisted PR. Signed webhooks and reviewer merge hints queue publication. [Validation gate](../internal/workflows/gate.go) · [Webhook](../internal/api/webhook.go) · [Approval endpoint](../internal/api/ops.go)
4. **Request a release.** The signed webhook, reviewer merge hint, worker reconciliation and `kfactory index` enqueue workspace-scoped work. The publication worker resolves GitHub identity and reads an immutable full tree, then stages a private index and compares retrieval with the pinned baseline. Evidence comes from the stored source versions, never from a provider. A merged file without valid evidence is left out: the release serves its last approved text and an operator is alerted ([ADR 0030](adr/0030-stored-evidence-and-withheld-changes.md)). A passing receipt binds the data, policy, ranking and generation before promotion.

A gap moves through these states ([`internal/domain/state.go`](../internal/domain/state.go)). A transient abstention (model unavailable, budget exhausted) or an operator triage reopens a gap closed for lack of evidence. Same-state moves are refused, so a no-op cannot look like progress. `verified` is the only state that means the published revision was checked after the merge.

```mermaid
flowchart TB
    new([new]) --> triaged --> investigating --> proposal_ready["proposal-ready"]
    proposal_ready --> awaiting_review["awaiting-review"]
    awaiting_review -->|"merged"| accepted
    accepted -->|"release promoted"| published --> verified([verified])
    new --> duplicate([duplicate])
    new --> rejected([rejected])
    awaiting_review -->|"closed or declined"| rejected
    accepted --> rejected
    awaiting_review -->|"head updated"| proposal_ready
    accepted -.-> awaiting_review
    triaged --> insufficient["insufficient-evidence"]
    investigating --> insufficient
    proposal_ready --> insufficient
    insufficient -.->|"reopened"| triaged
```

Rounded nodes are where a gap starts or ends. Any open state can also end `cancelled` or `failed`; those edges are left out of the drawing.

## Bounded agentic curator

Inside the `PrepareInvestigation` activity the curator ([`internal/curator`](../internal/curator/investigate.go)) runs a typed state machine: gather the gap, pinned tree and source descriptors, run configured extractors, then loop over a closed set of read actions (`search_knowledge`, `read_knowledge`, `list_allowed_sources`, `read_evidence`, `read_experience`, `read_feedback`) until the model calls `propose_patch` or `abstain`. The only door to data is the `Backend` interface, scoped to one attempt. The model is called through the `Completer` interface. Every call and read is reserved against a durable per-attempt budget in `curator_budgets` first, and each step is written to the append-only `curator_actions` ledger. A restart replays completed steps from the ledger. `propose_patch` is rebuilt by `BuildDecision`: spans are located and hashed against stored snapshot bytes, and `GroundEdits` ties each added sentence to a quote, a proven token swap or a reviewer acknowledgement. The result is a `ProposalDecision` (`curator_decisions`) whose edits and claims convert into the proposal shape the gate, PR and publication code already use, so candidate evaluation, OKF and skill validation, the PR, the human merge and the publication re-check are unchanged. The workflow carries identifiers only. New proposal kinds add typed tools or proposal builders to this module and reuse the registry, budget and validators. The [runbook](runbooks/agentic-curator.md) has the contract. The provider is an optional outbound call from the worker, shown as the opt-in model edge in the diagram.

## Experience ingestion

Agents can also report what happened during a task, not only what was missing. `POST /v1/experience/events` and `kfactory experience import` append sanitised, typed events (run start, knowledge retrieved or used, tool completed, human corrected, human flagged, run completed) to `experience_events`. A deterministic reducer folds each run's events into `experience_run_summaries`. A summary records completeness, an outcome and where the outcome came from. A missing outcome stays `unknown`. The module in [`internal/experience`](../internal/experience/doc.go) owns the boundary. Later learning stages read events by a `(received_at, id)` cursor, observed knowledge links and run summaries, and keep their own checkpoints. Ingestion is off by default and has no path to proposals, evidence or publication. Experience is a hypothesis input and never approved knowledge. The [runbook](runbooks/experience-ingestion.md) has the contract. The architecture diagram source is not regenerated for this module because no new process or external edge was added.

## Gap discovery

Agents rarely report every problem, so the worker also looks for repeated, knowledge-related failures in stored experience. The `discovery` batch job runs per workspace (default every 15 minutes, off until `learning.discovery_enabled`). It pages the experience stream by `(received_at, id)`, re-evaluate each touched run with pure detectors in [`internal/learning`](../internal/learning/doc.go), and record signals against candidates in `learning_candidates` in the same transaction that advances `detector_checkpoints`. A candidate needs a threshold of distinct failed runs with one stable signature and at least one knowledge signal. Infrastructure and unknown failures are classified and never eligible. An eligible candidate is linked to a gap through the `candidate_gap_links` outbox, which reserves the daily quota atomically. The gap is created by the existing gap service under the synthetic `detector` actor and queued through the canonical investigation start, so it follows the normal evidence, validation and review path. A candidate is a hypothesis: it cannot publish, call a source or open a pull request. [`internal/learning/discovery`](../internal/learning/discovery/doc.go) is the one mechanism that later detector kinds plug into. Each candidate read carries a derived reviewer label, `finding_kind` (workflow, domain, standard work, preference or dropped), and a `support` breakdown (distinct actors, a person's signal, source-backed, independent check); neither is stored or changes eligibility (ADR 0025). The [runbook](runbooks/gap-discovery.md) has the contract. The architecture diagram source is not regenerated because no new process or external edge was added.

## Source connectors, drift and revocation

The `sources` batch job runs per workspace. It reconciles the source registry with configuration, then pages each source's changes ([`internal/sources`](../internal/sources/types.go)) into immutable `source_snapshots`, append-only `source_changes`, per-object `source_objects` and a per-source `source_checkpoints` cursor that moves in the same transaction as the page. The connector contract is [`sdk/go/akfsource`](../sdk/go/akfsource). GitHub, Notion, Slack and SharePoint implement it and are registered there. SharePoint is a read-only Graph client. `POST /v1/sources/{id}/events` is a signed per-source webhook that enqueues a sync and does not call the provider itself. Each HTTP request reserves a durable budget first. Publication writes `knowledge_source_links` (release, item URI, source, location, snapshot) with the release. One database function, `source_access_allowed`, is the permission decision that public reads, baseline evaluation, the release gate and rollback all use. A tagged object (`authz_tags`) is visible only to a caller whose tags overlap. Empty tags leave the source decision in place. `RevokeTx` is the only revocation path: it withdraws affected items, advances the publication generation, purges bodies and, when the active release's links are incomplete, enters the existing hold and disables retrieval. A change to an object that an approved item cites becomes a `drift` candidate on the learning discovery detector and checkpoint. The stored versions are the evidence of the release gate and of investigations. The job does not wait for Temporal. See [Source connectors, drift and revocation](runbooks/sources.md) and [security](security.md#source-connectors-and-revocation). The sync job runs on the existing worker. The diagram shows the four providers and their signed webhooks.
## Data-access contracts

A DataAccess page can carry a validated `data_access` contract: the logical tool, read-only operation, permission policy name and parameter schema an agent needs to read current data, without a copy of the data and without granting access. [`internal/knowledge/dataaccess`](../internal/knowledge/dataaccess/doc.go) parses and validates it as pure metadata (`Validator.Validate(contract, registry, policy)`) and is used at five points: the curator's proposal gate (`GroundEdits`, so the deterministic synthesizer, the model and manual edits all pass the same check, including that each new normative value is inside a verified quote), the pre-PR vet in `internal/workflows/gate.go`, the publication evaluation, the index (which refuses an invalid contract and stores the typed, safe view in `knowledge_items.metadata`), and `kfactory validate`. `knowledge_search` takes `type: data-access` and `knowledge_get` returns the Markdown with a separate `data_access` field. The read statement serves a contract only inside its review window and scope, and the contract's `source_ref` is a reverse link in `knowledge_source_links`, so the source connectors decision withdraws it with its source. The curator writes `data-access/<domain>/<id>.md` from a descriptor an owner published in authoritative evidence, and abstains when the descriptor lacks a tool, policy reference or schema. There is no new table and no new process. See [Structured data-access contracts](runbooks/data-access.md) and [security](security.md#data-access-contracts). The architecture diagram source is not regenerated because no new process or external edge was added.


## Retrieval and context assembly

[`internal/retrieval`](../internal/retrieval/engine.go) is the one ranking engine. [`internal/knowledge/sections`](../internal/knowledge/sections/sections.go) cuts an approved body into citable sections at index time (`knowledge_sections`, a heading path, a byte span and a content digest). [`internal/index`](../internal/index/sections.go) reads them through the same SQL fragment that serves search and get, so approval, the pinned release, lifecycle, withdrawal, quarantine and source revocation are decided before any ranking or count. The engine reads through a `Source`. `retrieval.Public` is the only capability the HTTP API and the MCP server hold, and it reads the active release of the caller's workspace. `retrieval.EvaluationSource` reads one private candidate or one pinned release and is built only by the release gate and replay evaluation. Both rank with the same `Config`, whose digest joins the evaluator digest of a receipt. `knowledge_context` and `POST /v1/context` assemble whole sections under a conservative budget with URI, revision, section id and byte span on every fragment, caveats kept with their advice, overlap removed and links to skills and contracts of the same release followed. Optional graph expansion (ADR 0024, off by default) adds items related to the matches through `knowledge_edges`, derived by [`internal/knowledge/graph`](../internal/knowledge/graph/graph.go) at index time and read through the same visibility statement. The text is marked untrusted and nothing is executed. A `release_session_id` pins a read to the release that issued it and fails with `revision_changed` once the release moves. Vector fusion is opt-in, needs an operator-built embedder and an approved data policy, and falls back to section ranking with a warning. See [Retrieval](runbooks/retrieval.md), [security](security.md#retrieval-and-context) and [ADR 0006](adr/0006-retrieval-sections-and-vector.md). The architecture diagram source is not regenerated because no new process or external edge was added.

## Execution replay

[`internal/evaluations/replay`](../internal/evaluations/replay/doc.go) replays agent tasks. A `Harness` runs a dataset of `TaskCaseV1` cases against two arms. Each arm is a `KnowledgeReader` bound to one pinned release or one private candidate through `retrieval.EvaluationSource`, so both are ranked by the same engine and configuration. A `Runner` (the deterministic fixture runner by default, an opt-in model runner otherwise) acts in a fresh in-process world and the harness, not the runner, observes the world and applies the compiled checks. `Store` records the comparison, every trial and a receipt in append-only tables. `publication.Service.Execution` runs the replay inside candidate evaluation, after the retrieval phases, and fences promotion on a receipt that still verifies. A gap with an explicit link to a case is verified by execution proof, bound to the release and the comparison. `GET /v1/evaluations/executions` reads receipts and summaries, and `kfactory eval replay|link|show` is the operator surface. There is no new process or external edge, so the diagram source is not regenerated. See [Execution replay](runbooks/execution-replay.md), [Evaluation](evaluation.md) and [security](security.md#execution-replay).

## Learning metrics

[`internal/metrics/learning`](../internal/metrics/learning/doc.go) builds the learning effectiveness report. It adds no table: it reads run summaries (experience ingestion), candidates and signals (learning discovery), feedback classifications (feedback classification), gap events and release effects (publication control), proposal merge links, publication receipts and replay comparisons and trials (execution replay) in one read-only `REPEATABLE READ` transaction under row-level security (`postgres.WithWorkspaceSnapshot`), with a fixed query budget and a statement timeout. A typed registry defines each metric's ID, formula, cohort and time semantics, sources, owner and version, and the report carries those definitions, the data completeness counters and the caveats beside the figures. Replay cohorts are never pooled, and deterministic and live evidence stay separate. `GET /v1/metrics/learning` (curator or reviewer) and `kfactory metrics learning` render the same report, and `schemas/learning-metrics.schema.json` is its contract. [`internal/metrics/telemetry`](../internal/metrics/telemetry/telemetry.go) holds separate process counters with fixed label sets, served only on an opt-in, authenticated or loopback scrape address. See [Learning effectiveness metrics](runbooks/learning-metrics.md).

## Knowledge lifecycle and authority

[`internal/knowledge/lifecycle`](../internal/knowledge/lifecycle/doc.go) is the pure metadata, policy and serve-window code, and [`internal/knowledge/claims`](../internal/knowledge/claims/doc.go) the pure claim extraction and authority table. [`internal/governance`](../internal/governance/store.go) is the database side: `Scan` extracts claims from the items the active release serves and upserts distinct conflicts by a stable signature, `Schedule` opens review tasks and records expiry, `Withdraw` is the operator overlay and `LiftTx` is the only way a withdrawal ends. The index writes a `lifecycle` block into each item's metadata and applies `knowledge_lifecycle_ok` and `knowledge_withdrawn` in every read statement, beside the source connectors source check, so every read path agrees. Publication validates the metadata, lifts a withdrawal in the promotion transaction when the text changed and refuses a rollback target that carries a withdrawn item. A conflict becomes a `knowledge-conflict` candidate on the learning discovery detector and outbox, and so one gap. No new process or external edge exists, so the architecture diagram source is not regenerated. See [Knowledge lifecycle](runbooks/knowledge-lifecycle.md) and [security](security.md#knowledge-lifecycle-authority-and-withdrawal).

## Human feedback

People correct agents, and reviewers edit proposals. [`internal/feedback`](../internal/feedback/doc.go) keeps those observations without letting them act as evidence. `knowledge_submit_feedback` (stdio and remote MCP), `POST /v1/feedback`, `human.corrected` experience events and the merge of a pull request all create immutable rows in `feedback` with the actor and role taken from the credential, a bounded sanitised text, a release the workspace published and an idempotency key. Each row gets an append-only history in `feedback_classifications`: a kind (domain, procedure or data-access correction, preference, task context, temporary exception, review comment or unknown), a scope (task, actor, team, workspace), a validity window, an authority (`unverified`, `reviewer-attested`, `source-backed`), a reason code and a status. The deterministic rules decide first and an optional model (off by default) may only label what they left unknown. Only a durable workspace-scope correction is a lead. There is no workspace-wide unread queue or consumed marker.

An attempt asks `ListRelevantFeedback` for at most 20 observations that name its knowledge refs at its release, are linked from its learning candidate or come from a run their own actor owns. The proposal it produces is linked to exactly those, in the same transaction, with a disposition per link (`considered`, `cited`, `merged`, `rejected`, `superseded`, `duplicate`). The evidence validators set `source-backed` and nobody else can. A rejected proposal releases its feedback, and the same feedback needs new authoritative evidence before it can produce another proposal. A merged pull request is compared as proposal, approved head and merged tree, and the hunks are stored once as review-comment feedback with unknown attribution. Nothing starts a gap from a human edit. Classified durable feedback reaches the one candidate-to-gap mechanism of [gap discovery](#gap-discovery) through the `feedback-correction` detector and its own checkpoint, and experience corrections that are not durable stop counting toward `human-correction` candidates. Reviewers list, classify, attest and dismiss feedback through `GET/POST /v1/feedback` and `kfactory feedback`. The contract is in the [operations guide](operations-guide.md#human-feedback) and [security](security.md#human-feedback). The architecture diagram source is not regenerated because no new process or external edge was added.

## Procedure mining

The second half of the learning loop learns from success. [`internal/learning/procedure`](../internal/learning/procedure/doc.go) plugs into the same scanner as gap discovery: a detector emits one counted signal for a run that passed an independent objective check, and a `discovery.Hook` stores one link per proof-bearing run and decides eligibility from the links. A candidate is `procedure-opportunity` in `learning_candidates`, with its view in `procedure_candidates` and its links in `procedure_run_links`. The checkpoint, the per-kind window (14 days) and daily quota (5), dismissal, expiry and the candidate-to-gap outbox are the shared ones. Eligibility needs distinct runs with distinct proof references in the window and no unresolved counterexample, and a conflicting success and failure escalates. A claimed candidate becomes a `missing-procedure` gap whose text is fixed wording plus counts.

The investigation is the ordinary bounded one. For a gap behind a procedure candidate the curator reads the abstract steps through `read_procedure` and tries deterministic synthesis before any model: each numbered step is a verbatim sentence of an authoritative source with a verified span, checked by the same `BuildDecision` and `GroundEdits` as a model draft. An overlapping approved skill gets a minimal update. The result is a normal `create-skill` or `update` proposal that passes the release gate and the mined-skill rules, opens a pull request a person merges (a skill is never auto-merged), and is published only after publication re-verifies it. `procedure_synthesis_receipts` records what happened, derived from the gap, proposal and merge state, so repeating it changes nothing.

## Reconciliation and rollback

```mermaid
flowchart TB
    Webhook["Signed merge webhook"] --> Queue
    Hint["Reviewer merge hint"] --> Queue
    Recon["Worker reconciliation"] --> Queue
    Index["kfactory index"] --> Queue
    Queue["Workspace publication queue"] --> Control{"Hold or quarantine?<br/>read under the workspace row lock"}
    Control -->|"held"| Wait["Wait for an operator"]
    Control -->|"clear"| Tree["Resolve GitHub identity,<br/>read the immutable full tree"]
    Tree --> Validate["Validate OKF, skills,<br/>data-access contracts"]
    Validate --> Stage["Stage a private index"]
    Stage --> Gate{"Release gate against<br/>the pinned baseline"}
    Gate -->|"regression or invalid"| Reject["Reject, keep the active release"]
    Gate -->|"pass"| Receipt["Receipt binds data, policy,<br/>ranking and generation"]
    Receipt --> Promote["Promote: agents search it"]
    Operator["Operator on the local CLI"] -.->|"hold, rollback, resume,<br/>quarantine, clear-quarantine"| Control
```

The worker rechecks Git history and fences installation with the active generation and its operation lease. Reconciliation verifies each proposal's exact PR and surviving merged changes. An explicit gap-to-case link can establish retrieval proof from a failing baseline and passing release. Follow the [publication runbook](runbooks/publication.md) for held bootstrap and recovery.

Rollback and recovery are persistent operator actions. `kfactory publication hold|rollback|resume|quarantine|clear-quarantine` change the workspace control state in PostgreSQL, never Git, and the worker, reconciliation and `kfactory index` read that state under the workspace row lock before every promotion. A rollback holds the workspace, revalidates a previously installed release against the current trust policy and serves it. Nothing publishes again until an operator resumes under a validated head. Quarantine is persistent per commit and denies the invalid content, not only the SHA, by digest at any path. If no safe release can be proven, retrieval returns 503. See [security](security.md) and the [rollback and recovery runbook](runbooks/rollback.md).

## Investigation recovery

The operation ledger reserves external calls before invocation. Activity leases
fence database writes and a deterministic attempt branch enables exact PR
recovery. The [investigation recovery runbook](runbooks/investigation-recovery.md)
covers review parking, ambiguous pull requests and resuming the same attempt.

### Remote MCP and the agent SDK

[`internal/mcpserver`](../internal/mcpserver/remote.go) serves one tool list through two doors. Stdio is a trusted local process with a fixed workspace and actor. Streamable HTTP is network-facing and stateless: the HTTP layer checks Host, Origin, transport security, a bearer token, size, quota and concurrency before the MCP SDK sees a request, and hands the tools a verified credential. Tools read workspace, actor, role and scopes only from that credential. [`internal/auth`](../internal/auth/oauth.go) verifies OAuth 2.1 access tokens as a resource server (issuer, audience, expiry, JWKS) and maps the verified subject to a principal through a configured allowlist. The endpoint holds only the public retrieval capability and the published reader, so it cannot read a candidate or a historical release. [`sdk/go/akf`](../sdk/go/akf/doc.go) is the Go client: typed operations over the remote MCP endpoint or the control API, a run helper with stable event IDs and release pinning, and a mock-friendly `Backend`. The endpoint is off by default and factoryd refuses to start it with unsafe or incomplete configuration. See the [remote MCP runbook](runbooks/remote-mcp.md), [security](security.md#remote-mcp-over-streamable-http) and [ADR 0007](adr/0007-streamable-http-mcp.md). No new process exists. The diagram shows the agent reaching factoryd over stdio or Streamable HTTP MCP with an OAuth bearer.

## Banking showcase

The showcase is a harness, not a component. It adds no service, no table and no route, so [the interactive diagram](diagrams/architecture.json) does not change. It builds the production services (the SDK and remote MCP surface, the control API and its signed webhook, discovery, the investigation workflows, the bounded curator, the publication service with its retrieval and execution replay gates, retrieval and the learning metrics) around one workspace per scenario on PostgreSQL under the application role. Only the forge (`publish.Memory`, whose `HumanMerge` plays the reviewer), the GitHub, Slack and Notion fakes, a fake OAuth issuer and the scripted mock model are test fixtures. See [ADR 0008](adr/0008-banking-showcase.md), the [runbook](runbooks/banking-showcase.md) and the Mermaid diagram and sequence walkthrough in [`examples/banking/README.md`](../examples/banking/README.md#architecture-of-the-showcase).

## Deployment shapes

The topology above is the same wherever it runs: one factoryd and one worker per workspace, PostgreSQL, Temporal and the knowledge repository. Only the packaging changes.

| Shape | What runs | Where it is described |
|---|---|---|
| Local Compose | factoryd, factoryd-mcp, the worker, Temporal, both databases and a one-shot `factory-init`, for development only | [Local development](runbooks/local-development.md), [`deployments/compose.yaml`](../deployments/compose.yaml) |
| Kubernetes (Helm) | A factoryd Deployment and Service, a worker Deployment, a ConfigMap and a pre-install and pre-upgrade migration Job that alone holds the installer role; optional Ingress, HPA, PDBs and Prometheus rules | [Install on Kubernetes](runbooks/install-kubernetes.md), [Kubernetes operations](runbooks/kubernetes-operations.md), [Upgrade](runbooks/upgrade.md) |
| Serverless containers | factoryd scales with requests (it listens on `PORT`, reads `AKF_CONFIG_YAML` and probes itself with `-healthcheck`). The worker polls Temporal, so it runs only where an instance stays on with CPU allocated, never scaled to zero | [Serverless platforms](runbooks/install-serverless.md) |

```mermaid
flowchart LR
    subgraph Cluster["Kubernetes namespace: one Helm release per workspace"]
        Job["Migration Job<br/>pre-install, pre-upgrade<br/>kfactory init, installer role"]
        D["factoryd Deployment<br/>+ Service, optional Ingress, HPA"]
        Wk["factory-worker Deployment"]
        CM["ConfigMap<br/>env:NAME references only"]
    end
    Secrets["Existing Secrets<br/>database URLs, App key"] --> D
    Secrets --> Wk
    Secrets --> Job
    CM --> D
    CM --> Wk
    Job --> PG[("PostgreSQL")]
    D --> PG
    Wk --> PG
    D --> T["Temporal (external)"]
    Wk --> T
```

Temporal is external in every shape except Compose ([Temporal runbook](runbooks/temporal.md)). factoryd connects to it on first use, so a Temporal outage does not stop factoryd from starting. CI installs the chart on a kind cluster on every change (`kind-e2e`, [`deployments/kind/e2e.sh`](../deployments/kind/e2e.sh)).

## Regenerate the interactive diagram

The editable [Archify candidate](diagrams/architecture.json) records the reviewed Git commit and source line ranges. When the topology changes, update the candidate and its evidence against a committed revision. From the repository root, set `ARCHIFY_CLI` to the installed `bin/archify.mjs` path and run the command with Node and Chrome or Edge available.

```bash
archify_receipts=$(mktemp -d)
node "$ARCHIFY_CLI" finalize architecture docs/diagrams/architecture.json \
  docs/diagrams/architecture.html --repo-root . --quality showcase \
  --out-dir "$archify_receipts" --json
```

Keep the candidate and generated HTML together. Archify also writes a machine-local delivery receipt next to the HTML. Review the [security boundaries](security.md) and the [architecture decision records](adr/) for the design rationale.
