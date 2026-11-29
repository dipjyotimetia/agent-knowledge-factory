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

## MCP

v1 serves MCP over stdio. The process is bound to the workspace in its config. HTTP MCP is not exposed, so the remote MCP authorization profile is not required yet. The control API uses bearer tokens on `/v1/*`.
