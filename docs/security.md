# Security

Read ADR 0003 before enabling a real organization.

## Credentials

| Use | Where it lives | What it must not do |
|---|---|---|
| API bearer token | `AKF_*_TOKEN` environment variables | Cross a workspace boundary |
| Installer database URL | `AKF_INSTALLER_DATABASE_URL` | Serve HTTP requests |
| API database URL | `AKF_DATABASE_URL` as a non-superuser role | Bypass row-level security |
| Operator identity and database URL | `operator.actor_id` or `AKF_OPERATOR_ID`, and `AKF_OPERATOR_DATABASE_URL` as the `akf_operator` role | Be supplied by a client, a bearer token, an MCP tool or a command-line flag |
| GitHub read token | `env:GITHUB_READONLY_TOKEN` reference | Write to any repository |
| GitHub App private key | `env:GITHUB_APP_PRIVATE_KEY` reference | Merge, or write outside the knowledge repository |

The sample Compose password `akf` is a local default. Do not reuse it, and do not commit a filled-in `.env`.

## Gates that must stay red on failure

- Secret-bearing gap text is rejected and the audit payload is redacted.
- Public search, item reads and MCP resources resolve only the active approved release. Private evaluation reads hold a capability scoped to one candidate and its evaluation operation.
- Evidence that was not fetched through the allowlist stays `unverified` or `forged`.
- A proposal whose new claims do not resolve to pinned evidence is not publishable.
- Skill scripts are never executed.
- Webhook delivery IDs and queue operations commit together. Publication checks forge identity, immutable tree contents, source access, retrieval and the lease and generation fences.
- Investigation activity writes carry a workspace and lease fence. Attempt histories carry IDs and safe results.
- Trace payloads are sanitized before storage and expire under workspace retention. Gap links bind the workspace, run and authenticated actor. The worker rechecks the link through the persisted attempt.
- Experience events are append-only, sanitised and typed. Ingestion is off by default, needs an agent credential with a stable actor ID, and never opens a gap or proposal. Rejected input is never stored.
- Production pointer changes remain held pending KF-25.
- Every pointer change honors the persisted publication control state. Promotion, rollback, resume and quarantine failover all read the workspace row under its lock, and a hold, rollback or quarantine that committed first wins. A worker restart, a Git push, reconciliation or `kfactory index` cannot reverse a rollback.

## Publication control, rollback and quarantine (KF-25)

Trust model. Publication control is a local operator capability. It is not reachable through the HTTP API, the MCP server, reviewer approval, the curator or the worker, and `publication.Control` is constructed only by `kfactory`. Three independent boundaries enforce this:

1. Identity. The actor is `operator.actor_id` (or `AKF_OPERATOR_ID`) from the local configuration. It must differ from every token actor ID, the stdio actor and the platform identities. There is no `--actor` flag. The audit record and the control event carry that ID.
2. Database role. `akf_is_operator()` is true only for a superuser or a member of `akf_operator`. A trigger refuses any change from held to normal made by another role, and refuses control events other than `hold` from other roles. The runtime role `akf_app` has read access to control state, may enter a hold (which only restricts publication), and has no write grant on `release_quarantines`. The runtime role is not a member of `akf_operator`. This is a database boundary, not a convention.
3. Operation. Every mutating command needs `--yes` or an interactive confirmation of the workspace ID, and (except `hold`) the current generation from `kfactory publication status`. A stale generation fails without effect. An identical retry returns the first result.

What this does not claim. A superuser, or anyone who holds the operator DSN, is trusted. A compromised runtime role can still run arbitrary SQL against its own grants, including the pointer columns that promotion needs. KF-25 removes the ability to lift a hold, write quarantine or control records, or alter proof, not every direct pointer write. Protect the operator DSN like the installer DSN. Store it only on operator workstations or a jump host.

State and ordering.

- `workspaces.publication_hold` is the one stored flag. `publication_mode` (`normal` or `held`) is derived from it. `publication_generation` fences promotion, hold, rollback, resume, quarantine and clearing. `last_safe_release_id` and `retrieval_unavailable` complete the control state.
- `publication_control_events` is append-only (updates and deletes are refused, even for a superuser, except when a whole workspace is deleted). Each row records actor, stable reason code, expected and resulting generation, previous and target release and receipt, operation ID and a canonical request digest that makes retries idempotent. Each action also appends to the hash-chained audit log in the same transaction.
- `release_quarantines` is persistent per commit. Rows are never deleted. Clearing records the operator, a reason and the validation receipt.
- Reasons are stable codes. The optional note is at most 200 bytes, is rejected when it looks like a secret and is never logged elsewhere.

Rules.

- Rollback holds first, then selects a target only from releases this workspace previously installed with a passing receipt and no open quarantine. It reads the exact Git SHA, requires the tree digest recorded at install time, and revalidates the tree under the current policy: bundle structure, secret scan, current source authority (a revoked source rejects the target), and absolute critical retrieval checks. It rebuilds the index from that tree, then in one transaction installs it, marks the previous release superseded and moves the pointer. Both indexes are preserved. The workspace stays held. A refused rollback leaves the hold in force and the pointer unchanged. Staged candidates, unknown SHAs, other workspaces' releases, failed receipts and unverifiable trees are rejected.
- Quarantine denies a commit and its invalid content, not its descendants by SHA alone. At quarantine time the changed files relative to the previous release are recorded as content digests. A later tree is denied while it still contains that content and is evaluated normally once the content is gone. If the changed content cannot be identified (for example the forge is unreachable), the quarantine is recorded as unresolved and every descendant stays denied until an operator clears it. Quarantined content is excluded from public reads. If the quarantine covers the active release, the same transaction moves to a revalidated safe release, or clears the pointer and disables retrieval. Retrieval then returns HTTP 503 `retrieval_unavailable`. Rows for the quarantined commit are retained for forensics but are not readable through any public route or historical revision.
- Resume validates the current Git head under the same gate as a queued release, including quarantine, remediation and current source authority, and then queues a promotion under the new generation. The previous release stays active while that operation runs. If the worker's validation of the queued head fails, the worker puts the workspace back into a hold in the same transaction that rejects the operation. A resume whose validation fails changes nothing.
- Clearing a quarantine requires a new passing validation of the quarantined commit. It does not publish and does not resume.
- Proof is tracked per release in `gap_release_effects`. A rollback or quarantine marks proof for a release no longer served as `inactive` or `invalidated`. It never changes a gap's lifecycle state. A confirmed regression (`regression-confirmed`) opens a linked recurrence gap. Legacy `legacy-unverified` verification is never reported as currently effective.
- No control action writes to Git. The curator and the MCP surface still have no Git write tools. Recovery from a bad change is a human Git revert pull request followed by resume.
- If the forge or the database is unavailable, the active pointer is kept. A rollback that cannot complete leaves its hold in effect.

Upgrade. Migration 011 holds every existing workspace, records a `migration` control event and marks a pointer that has no verified release as legacy and unavailable. It does not infer approval from legacy rows.

## Experience ingestion

KF-26 stores sanitised signals from task runs. The full operator and privacy guide is [Experience ingestion](runbooks/experience-ingestion.md). The security properties are:

- **Authority.** Workspace and actor come from the bearer credential, never from the request. Only `agent` credentials submit. A credential without a configured `actor_id` is refused with `403 actor_required`, and a client field cannot supply or change an actor. Operator imports run from the trusted local config under `traces.operator_actor_id`, delegate each run to a configured owner, and are audited. Stdio MCP gains no experience tool.
- **Ownership.** The first actor to submit a run owns it. Another actor cannot attach events to that run, to a run that has another actor's trace record, or to a trace ID another actor used. Denials use opaque reason codes. Run and trace IDs are correlation keys, not credentials. Reads of another actor's run answer 404.
- **Not evidence.** An experience event, a knowledge reference and a run outcome are observations. A reference records what the client says it saw, with `provenance=observed`. An outcome from a check is a stored claim, not a verified fact. Ingestion has no write path into proposals, evidence snapshots, gaps, evaluations or publication. Correction text is untrusted data that no route returns.
- **Redaction before persistence.** Every client string is scanned with the secret rules before the pattern and type checks. Unknown fields, attributes and schema versions are rejected, so there is no free-form map. Correction text is off by default, bounded to 2 KiB, rejected when it holds a credential, and has contact and card identifiers replaced. Rejected input leaves only a reason code and, for a secret, a redacted audit record that names the rule.
- **Bounds.** Batches are limited to 100 events and 1 MiB before decoding. JSON is checked for duplicate keys and depth before interpretation. Quotas apply per actor, and a run is capped. Future timestamps beyond the clock skew and historical events beyond retention are rejected. The adapters read local files through the same no-symlink reader as trace import and never fetch a URL.
- **Isolation.** All four tables carry `workspace_id` with forced row-level security and policy `USING` and `WITH CHECK` clauses. The application role has no `UPDATE` on events, so a stored event cannot be changed. Idempotency is unique per workspace, actor and client event ID. A reused key with different content is a conflict. Batches in a workspace serialise on an advisory lock so consumer cursors do not skip rows.
- **Retention.** Content, links and summaries expire with workspace retention (or `experience.retention_days`). Receipts hold a reason code and a digest of accepted content only, and outlive content. A digest is not anonymous. Expired content is never restored from a receipt. Retention audits counts only.
- **Failure behaviour.** A missing store, a disabled flag, a missing actor and a cancelled request all store nothing. The cancelled and store-failure responses are retryable and a retry is counted once. Metrics have no ID or payload labels.

## Gap discovery

KF-27 derives learning candidates from experience events. The operator guide is [Gap discovery](runbooks/gap-discovery.md). The security properties are:

- **Not authority.** A candidate is an untrusted hypothesis. It has no write path to evidence, proposals, publication or sources. The detector holds no forge, source or model client. Every gap it creates enters the normal investigation queue, where claims still have to resolve to pinned evidence and a human merges.
- **Identity.** Gaps are filed under the synthetic actor `detector`, built by worker code. The name is reserved: no bearer token, stdio binding, trace owner or operator can take it, and a client's own gap with the same `client_event_id` does not collide with the detector's. The candidate routes need a `curator` or `reviewer` token and no route triggers a scan, so an agent cannot invoke the detector as a privileged actor.
- **Non-knowledge failures abstain.** Timeouts, network, authentication, rate limits, outages and unknown failures are classified from a trusted code policy and never make a candidate eligible. A retrieval miss or failed check in a run that also had an infrastructure error is recorded as ambiguous and not counted. A failure after retrieval alone is treated as correlation. Gap text says hypothesis and claims no root cause.
- **No content.** Detectors read typed fields only. Correction text is stripped before detection and never reaches a candidate, signal, gap, audit record, metric or API response. Task kind and knowledge URI are re-validated before they enter gap text. Signals hold event, run and actor identifiers and enumerated reasons.
- **Abuse limits.** Eligibility counts distinct runs, optionally distinct actors. Scans touch at most 100 candidates, at most 20 new gaps are created per rolling 24 hours, excess stays visible as backlog, and operators can dismiss with a reason. The observed release is a client claim and can split signatures. The scan and daily quotas bound that fan-out.
- **Isolation.** All four tables carry `workspace_id` with forced row-level security and `USING` and `WITH CHECK` policies. Cross-workspace reads answer 404. The checkpoint is per workspace and the scan and quota take per-workspace advisory locks.
- **Operator control.** A database trigger lets only the operator role dismiss a candidate and forbids reopening one. Dismissal, expiry, eligibility, linking and failed links write audit records with counts and codes only. A linked candidate is the receipt for its gap and is neither expired nor deleted.
- **Failure behaviour.** A missing store, a disabled flag or a cancelled context fails the scan without advancing the checkpoint. A moved checkpoint abandons the page. A crash between claim, gap creation and investigation start is recovered by the idempotent outbox.

## MCP

v1 serves MCP over stdio. The process is bound to the workspace in its config. HTTP MCP is not exposed, so the remote MCP authorization profile is not required yet. The control API uses bearer tokens on `/v1/*`.
