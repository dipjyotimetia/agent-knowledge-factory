# Security

Read ADR 0003 before enabling a real organization.

## Credentials

| Use | Where it lives | What it must not do |
|---|---|---|
| API bearer token | `AKF_*_TOKEN` environment variables | Cross a workspace boundary |
| Installer database URL | `AKF_INSTALLER_DATABASE_URL` | Serve HTTP requests |
| API database URL | `AKF_DATABASE_URL` as a non-superuser role | Bypass row-level security |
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

## MCP

v1 serves MCP over stdio. The process is bound to the workspace in its config. HTTP MCP is not exposed, so the remote MCP authorization profile is not required yet. The control API uses bearer tokens on `/v1/*`.
