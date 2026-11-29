# Architecture

Agent Knowledge Factory maintains the knowledge that coding and testing agents retrieve. Agents report gaps, the curator proposes evidence-backed edits, and humans review and merge those edits in a separate GitHub knowledge repository. Publication makes an approved Git revision available to agent search.

[Interactive architecture diagram](diagrams/architecture.html) · [Archify source](diagrams/architecture.json)

Open the HTML file from a checkout in a browser. GitHub displays the file as source, and the [README Mermaid overview](../README.md#architecture) renders inline on GitHub.

## Runtime and data ownership

| Component | Responsibility |
|---|---|
| [`factoryd`](../cmd/factoryd/main.go) | Runs the HTTP control API and, with `-mcp`, serves workspace-bound MCP on stdio in the same process. The HTTP API offers bearer-authenticated search and operations, a read-only review view, and a signed GitHub webhook endpoint. |
| [`kfactory`](../cmd/kfactory/main.go) | Provides operator commands for workspace initialization, validation, indexing, gap intake, curation, evaluation, audit verification, and publication requests. `serve` runs the HTTP surface. |
| [Temporal and `factory-worker`](../cmd/factory-worker/main.go) | Temporal keeps durable workflow state. The worker registers the V2 investigation, drain and retention workflows on a workspace-scoped queue. A worker loop dispatches queued starts and feeds the publication queue. Workflow code orchestrates activities and waits for signals. Model and HTTP calls run outside workflow code. |
| [PostgreSQL 18](../migrations/) | Holds workspace-scoped gaps, proposals, audit events, evidence snapshots, evaluation records, experience events and run summaries, and the rebuildable search index. The workspace's `published_sha` selects the default revision. The factory database and Temporal's backing database are separate in [Compose](../deployments/compose.yaml). |
| [GitHub knowledge repository](runbooks/github-app.md) | Holds the approved Git history for OKF v0.3 concepts, Agent Skills, and data-access pages. The scoped GitHub App writes proposal branches and opens PRs. Humans merge through GitHub under the configured branch protection. |

The banking evidence repository is separate from the knowledge repository. The [GitHub source adapter](../internal/ingestion/github/adapter.go) reads allowlisted paths at a pinned commit. Optional [Notion and Slack connectors](../internal/workflows/evidence.go) supply secondary evidence. Agent Skill scripts are indexed as untrusted bytes.

## Knowledge maintenance loop

1. **Retrieve and report.** MCP search and get use the workspace index. Default search returns approved, stable items at the published revision. PostgreSQL full-text search is the default. `SEARCH_MODE=hybrid` reranks full-text hits locally with hashed-token similarity. MCP or `kfactory gaps report` accepts a gap, validates it, applies idempotency and deduplication, and audits the result. Secret-bearing reports are rejected with a redacted audit record. Intake and scheduled drain enqueue the same canonical investigation attempt. [Index](../internal/index/index.go) · [Gap service](../internal/gaps/service.go)
2. **Prepare a proposal.** `InvestigateGapWorkflowV2` carries workspace, gap, attempt, release and policy IDs. Its activities read the pinned release tree and attempt-specific evidence and feedback. The curator runs configured deterministic extractors first, then, only if the workspace enabled a model, a bounded investigation (see below). An actionable proposal needs claims grounded in exact evidence spans before it can reach review. [Workflow](../internal/workflows/workflow.go) · [Curator](../internal/curator/investigate.go)
3. **Validate and request review.** The worker validates the proposed OKF bundle and Agent Skills. When evaluation cases are configured, it checks for critical retrieval regressions before opening a PR. The workflow waits for review. A PR head update triggers revalidation, and closing without a merge rejects the proposal. The worker observes the exact persisted PR. Signed webhooks and reviewer merge hints queue publication. [Validation gate](../internal/workflows/gate.go) · [Webhook](../internal/api/webhook.go) · [Approval endpoint](../internal/api/ops.go)
4. **Request a release.** The signed webhook, reviewer merge hint, worker reconciliation and `kfactory index` enqueue workspace-scoped work. The publication worker resolves GitHub identity and reads an immutable full tree, then stages a private index and compares retrieval with the pinned baseline. A passing receipt binds the data, policy, ranking and generation before promotion.

## Bounded agentic curator

Inside the `PrepareInvestigation` activity the curator ([`internal/curator`](../internal/curator/investigate.go)) runs a typed state machine: gather the gap, pinned tree and source descriptors, run configured extractors, then loop over a closed set of read actions (`search_knowledge`, `read_knowledge`, `list_allowed_sources`, `read_evidence`, `read_experience`, `read_feedback`) until the model calls `propose_patch` or `abstain`. The only door to data is the `Backend` interface, scoped to one attempt. The model is called through the `Completer` interface. Every call and read is reserved against a durable per-attempt budget in `curator_budgets` first, and each step is written to the append-only `curator_actions` ledger. A restart replays completed steps from the ledger. `propose_patch` is rebuilt by `BuildDecision`: spans are located and hashed against stored snapshot bytes, and `GroundEdits` ties each added sentence to a quote, a proven token swap or a reviewer acknowledgement. The result is a `ProposalDecision` (`curator_decisions`) whose edits and claims convert into the proposal shape the gate, PR and publication code already use, so candidate evaluation, OKF and skill validation, the PR, the human merge and the publication re-check are unchanged. The workflow carries identifiers only and its code did not change, so recorded histories replay. KF-29 to 33 add typed tools or proposal builders to this module and reuse the registry, budget and validators. The [runbook](runbooks/agentic-curator.md) has the contract. The architecture diagram source is not regenerated because no new process or external edge was added. The provider is an optional outbound call from the worker that was already present.

## Experience ingestion

Agents can also report what happened during a task, not only what was missing. `POST /v1/experience/events` and `kfactory experience import` append sanitised, typed events (run start, knowledge retrieved or used, tool completed, human corrected, run completed) to `experience_events`. A deterministic reducer folds each run's events into `experience_run_summaries`. A summary records completeness, an outcome and where the outcome came from. A missing outcome stays `unknown`. The module in [`internal/experience`](../internal/experience/doc.go) owns the boundary. Later learning stages read events by a `(received_at, id)` cursor, observed knowledge links and run summaries, and keep their own checkpoints. Ingestion is off by default and has no path to proposals, evidence or publication. Experience is a hypothesis input and never approved knowledge. The [runbook](runbooks/experience-ingestion.md) has the contract. The architecture diagram source is not regenerated for this module because no new process or external edge was added.

## Gap discovery

Agents rarely report every problem, so the worker also looks for repeated, knowledge-related failures in stored experience. `DiscoverLearningWorkflow` runs on a per-workspace schedule (default every 15 minutes, off until `learning.discovery_enabled`). Its activities page the experience stream by `(received_at, id)`, re-evaluate each touched run with pure detectors in [`internal/learning`](../internal/learning/doc.go), and record signals against candidates in `learning_candidates` in the same transaction that advances `detector_checkpoints`. A candidate needs a threshold of distinct failed runs with one stable signature and at least one knowledge signal. Infrastructure and unknown failures are classified and never eligible. An eligible candidate is linked to a gap through the `candidate_gap_links` outbox, which reserves the daily quota atomically. The gap is created by the existing gap service under the synthetic `detector` actor and queued through the canonical investigation start, so it follows the normal evidence, validation and review path. A candidate is a hypothesis: it cannot publish, call a source or open a pull request. [`internal/learning/discovery`](../internal/learning/discovery/doc.go) is the one mechanism that later detector kinds plug into. The [runbook](runbooks/gap-discovery.md) has the contract. The architecture diagram source is not regenerated because no new process or external edge was added.

## Human feedback

People correct agents, and reviewers edit proposals. [`internal/feedback`](../internal/feedback/doc.go) keeps those observations without letting them act as evidence. `knowledge.submit_feedback` (stdio MCP), `POST /v1/feedback`, `human.corrected` experience events and the merge of a pull request all create immutable rows in `feedback` with the actor and role taken from the credential, a bounded sanitised text, a release the workspace published and an idempotency key. Each row gets an append-only history in `feedback_classifications`: a kind (domain, procedure or data-access correction, preference, task context, temporary exception, review comment or unknown), a scope (task, actor, team, workspace), a validity window, an authority (`unverified`, `reviewer-attested`, `source-backed`), a reason code and a status. The deterministic rules decide first and an optional model (off by default) may only label what they left unknown. Only a durable workspace-scope correction is a lead. KF-17's workspace-wide unread queue and consumed marker are gone for new processing.

An attempt asks `ListRelevantFeedback` for at most 20 observations that name its knowledge refs at its release, are linked from its learning candidate or come from a run their own actor owns. The proposal it produces is linked to exactly those, in the same transaction, with a disposition per link (`considered`, `cited`, `merged`, `rejected`, `superseded`, `duplicate`). The evidence validators set `source-backed` and nobody else can. A rejected proposal releases its feedback, and the same feedback needs new authoritative evidence before it can produce another proposal. A merged pull request is compared as proposal, approved head and merged tree, and the hunks are stored once as review-comment feedback with unknown attribution. Nothing starts a gap from a human edit. Classified durable feedback reaches the one candidate-to-gap mechanism of [gap discovery](#gap-discovery) through the `feedback-correction` detector and its own checkpoint, and experience corrections that are not durable stop counting toward `human-correction` candidates. Reviewers list, classify, attest and dismiss feedback through `GET/POST /v1/feedback` and `kfactory feedback`. The contract is in the [operations guide](operations-guide.md#human-feedback-kf-29) and [security](security.md#human-feedback). The architecture diagram source is not regenerated because no new process or external edge was added.

## Reconciliation and rollback

The worker rechecks Git history and fences installation with the active generation and its operation lease. Reconciliation verifies each proposal's exact PR and surviving merged changes. An explicit gap-to-case link can establish retrieval proof from a failing baseline and passing release. Follow the [publication runbook](runbooks/publication.md) for held bootstrap and recovery.

Rollback and recovery are persistent operator actions. `kfactory publication hold|rollback|resume|quarantine|clear-quarantine` change the workspace control state in PostgreSQL, never Git, and the worker, reconciliation and `kfactory index` read that state under the workspace row lock before every promotion. A rollback holds the workspace, revalidates a previously installed release against the current trust policy and serves it. Nothing publishes again until an operator resumes under a validated head. Quarantine is persistent per commit and denies the invalid content, not only the SHA. If no safe release can be proven, retrieval returns 503. See [security](security.md) and the [rollback and recovery runbook](runbooks/rollback.md).

## Investigation recovery

The operation ledger reserves external calls before invocation. Activity leases
fence database writes and a deterministic attempt branch enables exact PR
recovery. The [investigation upgrade runbook](runbooks/investigation-upgrade.md)
covers legacy PR import, review parking and resuming the same attempt.

## Regenerate the interactive diagram

The editable [Archify candidate](diagrams/architecture.json) records the reviewed Git commit and source line ranges. When the topology changes, update the candidate and its evidence against a committed revision. From the repository root, set `ARCHIFY_CLI` to the installed `bin/archify.mjs` path and run the command with Node and Chrome or Edge available.

```bash
archify_receipts=$(mktemp -d)
node "$ARCHIFY_CLI" finalize architecture docs/diagrams/architecture.json \
  docs/diagrams/architecture.html --repo-root . --quality showcase \
  --out-dir "$archify_receipts" --json
```

Keep the candidate and generated HTML together. Archify also writes a machine-local delivery receipt next to the HTML. Review the [security boundaries](security.md) and the [architecture decision records](adr/) for the design rationale.
