# Plan status

Updated against Implementation Plan v1.0 after the post-MVP gap work. `main` at the start of this work was `01f1267`.

## In scope and implemented in this stack

- Gap reports from MCP and `kfactory gaps report` start `TriageGapWorkflow` when `TEMPORAL_ADDRESS` is set. `kfactory curate` refuses to start, and does not print a workflow id, when that variable is unset. The workflow id is `curate-<workspace>-<gap>` and a second start is ignored.
- `POST /v1/github/webhook` checks `X-Hub-Signature-256` with HMAC-SHA256 in constant time, records the delivery id once, signals `review` with the merge SHA, revalidates on `synchronize`, and reconciles a push to `workspace.default_branch`. `factoryd` and `kfactory serve` both wire that signal and the delivery store. Reconcile uses the publisher built from the workspace repository. The worker also reconciles every minute.
- Temporal Cloud API keys (`TEMPORAL_API_KEY`) and mTLS (`TEMPORAL_TLS_CERT`, `TEMPORAL_TLS_KEY`, `TEMPORAL_TLS_CA`) are accepted by `factoryd`, `kfactory`, and `factory-worker`.
- Source snapshots, evidence links, agent runs, validation runs, and evaluation cases/runs are written in Postgres. Proposal rows store the diff, source revisions, conflicts, and token counts. Snapshot text is not written to Git.
- `Open` validates OKF and Agent Skills and refuses a critical retrieval regression before creating a pull request. `Publish` marks the gap `verified` when a targeted evaluation case improves after promotion. The previous Git SHA is marked `superseded_by`.
- Authenticated routes: `GET /v1/gaps`, `GET /v1/gaps/{id}`, `GET /v1/proposals`, `GET /v1/evaluations`.
- Search results include `last_reviewed`. Secret-shaped queries are logged as `[redacted]` and are not searched.
- Curation budgets load from config and the source-fetch cap is enforced. `kfactory retain` deletes old query logs and snapshots. `kfactory export` omits snapshot bodies and refuses a secret-shaped payload.
- Audit rows are hash-chained.
- Missing procedures can create one skill from a contract sentence. `model.Gate` runs only after the deterministic curator abstains.
- CLI: `kfactory curate`, `eval`, `serve`, `retain`, `export`, `audit verify`, and `publication` (status, hold, rollback, resume, quarantine, clear-quarantine).
- `make dev-up` starts `factory-worker` and passes `TEMPORAL_ADDRESS` to `factoryd`. The image includes `/factory-worker`. `factoryd -mcp` serves HTTP and stdio MCP together. Compose service `factoryd-mcp` is the attached MCP process.
- CI adds gitleaks, gosec, an SPDX SBOM, a Temporal plus Postgres loop, and an opt-in GitHub App job. Release blobs are signed with keyless cosign.

Specs for this section are `specs/KF-11.md` through `specs/KF-21.md`.

## Added after the fundamentals review

- create-skill proposals persist, webhooks retry after a failed signal, and a candidate index is scored before it is published.
- On the review-signal path, `verified` requires a targeted `expects_change` case to improve. Reconciliation can advance gaps with proposals to `verified` after the index is promoted. Decision cases are part of the candidate index gate.
- Gap reports can carry `suggested_edit`. The canonical investigation considers observed and expected behavior, scoped feedback and sanitized human turns from a valid `trace_ref`.
- A human-only line on the merged tree became a follow-up gap. KF-29 replaced this: the edit is captured as review-comment feedback and starts no gap until a reviewer classifies it.
- `DrainOpenWorkflow` refetches evidence on `CURATION_INTERVAL` (default 24h).
- `data-access` is a third item type. The banking fixture has `events/movement-query.md`.
- Trace import accepts JSON and OpenTelemetry GenAI attributes, with secret and simple PII redaction.
- The cadence pass scans the corpus for conflicting claim patterns.
- Notion and Slack are read-only allowlisted adapters. `publish.Directory` is a second writer. GitHub still opens pull requests.
- `SEARCH_MODE=hybrid` reranks full-text hits. pgvector itself is `docs/sql/pgvector.sql` and is not installed in CI.
- `GET /v1/review` is a read-only authenticated view. It does not merge.

## KF-26 experience ingestion

Implemented against `specs/KF-26.md` (acceptance 26-A to 26-F; test names carry the IDs) in `internal/experience`, `internal/api/experience.go`, `cmd/kfactory/experience.go`, `migrations/012_experience_events.sql` and `schemas/experience-envelope.schema.json`. Ingestion is off by default. It stores sanitised, append-only events, links, deterministic run summaries and content-free receipts, with no automatic proposal or publication. The V2 integration decisions for KF-27, 29, 30, 35, 36 and 37 are in the [runbook](runbooks/experience-ingestion.md#for-downstream-specs). Not done: an MCP experience tool, a raw OTLP receiver, verification of independent checks, a consumer outbox (consumers poll the cursor) and regeneration of the architecture diagram.
## KF-27 proactive gap discovery

Implemented against `specs/KF-27.md` (acceptance 27-A to 27-F; test names carry the IDs) in `internal/learning` (pure detectors, signatures, scoring), `internal/learning/discovery` (scanner, checkpoint, quota, outbox, dismissal, expiry), `internal/workflows/discovery.go` (`DiscoverLearningWorkflow`), `internal/api/learning.go`, `cmd/kfactory/learning.go`, `migrations/013_learning_candidates.sql` and `schemas/learning-candidate.schema.json`. Discovery is off by default and requires experience ingestion. Fixtures in `internal/learning/learningtest` replay deterministically against pure detectors and PostgreSQL. Limits: detection depends on client-supplied error codes, the observed release is an unverified client claim, `retrieval_empty` needs an explicit error code because an empty retrieval event cannot be ingested (KF-26 requires references on retrieval events), signatures aggregate retrieval misses per task kind, only three detector kinds ship (tool misuse, drift and procedure opportunity are plug-in points for KF-36, 31 and 30), schedule intervals are not updated in place, and the architecture diagram is not regenerated.

## KF-28 bounded agentic curator

Implemented against `specs/KF-28.md` (acceptance 28-A to 28-G; test names carry the IDs) in `internal/curator` (`investigate.go`, `tools.go`, `budget.go`, `grounding.go`, `draft.go`, `prompt.go`, `extract.go`, `legacy.go`), `internal/model` (typed provider errors, HTTPS and no-redirect adapter), `internal/investigation/curator_ledger.go` and `curator_scope.go`, `internal/workflows/agentic.go`, `migrations/014_agentic_curator.sql`, `schemas/curator-decision.schema.json` and `schemas/proposal.schema.json` (schema 2, backward compatible). The bounded investigation replaces the single-shot advisor. Deterministic extractors are explicit configuration: no rule is enabled by default and a second domain needs only `curation.extractors`. The banking flow is unchanged and still lists `movement-dedupe-key`. Not done: delete operations (the publisher has no tombstone, so they are rejected), semantic entailment (ambiguous sentences go to reviewer acknowledgement and are labelled unverified), a CLI or API view of a decision (the gap history, `curator_decisions` and the audit event carry it), source discovery beyond the configured snapshots (KF-31), regeneration of the architecture diagram, and a live provider run, which is opt-in. The old advisor path remains for the synchronous demo flow and accepts a model proposal only through the span validators. See the [runbook](runbooks/agentic-curator.md).

## KF-29 human feedback classification and learning

Implemented against `specs/KF-29.md` (acceptance 29-A to 29-F; test names carry the IDs) in `internal/feedback` (store, deterministic and optional model classification, scoped selection, proposal links, semantic review diff, experience ingestion, discovery adapter), `internal/investigation` (attempt selection and link release), `internal/workflows` (`steps.go`, `human.go`, `investigation_activities.go`), `internal/learning` and `internal/learning/discovery` (`FeedbackDetector`, correction gating, feedback checkpoint), `internal/gaps`, `internal/mcpserver`, `internal/api/feedback.go`, `cmd/kfactory/feedback.go`, `migrations/015_feedback_classification.sql` and `schemas/feedback.schema.json`. It supersedes KF-17 workspace-wide consumption: `UnreadFeedback`, `ConsumeFeedback` and `HumanLines` are removed, and no code reads or writes `consumed_at`. Feedback is an observation with an immutable record, an append-only classification, per-proposal links with dispositions and a retention path. `source-backed` authority comes only from the evidence validators, and a reviewer attestation is a lead. The optional model classifier is off by default. Intentional behaviour changes (explained in the tests and in [Human feedback](operations-guide.md#human-feedback-kf-29)): migrated and unclassified feedback is not offered to a curator until a person classifies it, new submissions need a `kb://` URI and a published release, and a human edit of a pull request opens no follow-up gap by itself. For KF-30 and KF-33 the interfaces are `feedback.Store.ListRelevantFeedback`, `LinkProposalTx`, `DisposeTx`, `Decide` and the `learning.FeedbackDetector` plug-in, and the tables `feedback`, `feedback_classifications` (`feedback_current`), `proposal_feedback_links` and `review_corrections`. Not done: a forge identity resolver for attribution of human edits (the hook exists and is unwired), per-team ACLs (team scope is metadata only), a single attested correction opening a gap without the shared threshold, an MCP tool for reviewers, a view of feedback in `GET /v1/review`, and regeneration of the architecture diagram. Live Temporal tests were run and no workflow code changed, so recorded histories replay.

## KF-30 successful procedure mining and skill synthesis

Implemented against `specs/KF-30.md` (acceptance 30-A to 30-F; test names carry the IDs) in `internal/learning/procedure` (reducer, signature, detector, `discovery.Hook`, candidate view, run links, overlap, deterministic synthesis, receipts), `internal/learning/discovery` (the shared scanner gained `Hook`, per-kind window, daily quota and actor rule, `Reports`, `AfterScan` and `Reevaluate`), `internal/curator` (`read_procedure`, `ProcedureSynth`, method `procedure`), `internal/knowledge/skills` (`ValidateProcedure`), `internal/workflows` (gate hook, review notes, wiring), `internal/config` (`learning.procedure_*`), `cmd/kfactory` (`learning resolve`), `migrations/017_procedure_mining.sql` and `schemas/procedure-candidate.schema.json`. It is off by default (`learning.procedure_mining_enabled`) and needs discovery. A procedure candidate is `procedure-opportunity` in the shared tables, so the checkpoint, window, quota, dismissal, expiry and gap outbox are the KF-27 ones and no second pipeline exists. Eligibility needs 3 distinct runs with distinct independent check references in 14 days and no unresolved counterexample. A self-reported success, an unknown outcome, an unlisted or privileged tool and an unrecovered tool failure never count, and a conflicting success and failure escalates and opens no gap. Skills are synthesised deterministically, each step a verbatim authoritative quote with a verified span, through the same `BuildDecision`, `GroundEdits` and KF-22 gate as a model proposal. An overlapping approved skill gets a minimal update. A pull request is the only output, and a human merges it. No workflow code changed, so recorded histories replay, and live Temporal tests were run. See the [runbook](runbooks/procedure-mining.md). Not done: verification of the check reference (KF-26 stores it), argument-level patterns (the shape holds tool names only), proof that a merged skill helps (effectiveness stays `unmeasured` until KF-35), a model-assisted rewrite of the reviewer-confirmed sections, an MCP or HTTP resolve route (operator CLI only), and regeneration of the architecture diagram.

## V2 wave A: safety

- KF-25 persistent rollback and publication quarantine: implemented. A rollback holds the workspace, revalidates a previously installed release and serves it. The hold, the generation and persistent quarantines survive restart and gate every promotion. No control action writes to Git. Acceptance tests 25-A to 25-G pass. Migration 011 holds every existing workspace. See `docs/runbooks/rollback.md`. Limits: the changed-content check covers added and modified files, not deletions. The operator DSN is trusted. Proof for a re-promoted release stays inactive until it is proven again.

## Still deferred

Streamable HTTP MCP, Kubernetes, a graph database, model training, and billing. Live Notion or Slack workspaces and a pgvector extension are opt-in and are not required for CI.

## Owner setup for a live GitHub App

Set repository variable `RUN_GITHUB_SANDBOX` to `true` and these secrets: `GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET`. The knowledge repository also needs human CODEOWNERS and branch protection that the app cannot bypass. See `docs/runbooks/github-app.md`.
