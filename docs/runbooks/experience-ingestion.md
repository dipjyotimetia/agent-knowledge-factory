# Experience ingestion

Experience is a sanitised, immutable signal from a task run: which knowledge a run retrieved, which tools it called, whether a human corrected it and how it ended. It is a hypothesis input for later learning stages. It is never evidence, never approved knowledge and never a credential. Ingestion opens no gap, proposal or pull request and publishes nothing.

Experience ingestion is **off by default** and independent of gap intake.

## Enable and disable

```yaml
experience:
  enabled: true                 # default false
  max_batch_bytes: 1048576      # lowers the 1 MiB ceiling, never raises it
  max_events_per_batch: 100     # lowers the 100 ceiling, never raises it
  rate_events_per_minute: 100   # per actor, counted over a sliding minute
  max_events_per_run: 5000
  clock_skew: 5m                # future occurred_at beyond this is rejected
  allow_correction_text: false  # default false; see the privacy guide
  retention_days: 0             # 0 uses workspace.retention_days
  receipt_retention_days: 0     # 0 uses twice the content retention
```

- While `enabled` is false, `POST /v1/experience/events` and the read routes answer `503` with code `experience_disabled` after authentication, and remote MCP does not register `experience.submit_events`. `sdk/go/akf` reports both as `ErrExperienceDisabled`, does not retry it, and lets `WithRun` succeed with the run's events dropped. `kfactory experience import` refuses to run. There is no anonymous route.
- To stop ingestion, set `enabled: false` and restart `factoryd`. Stored data stays until retention removes it. Tokens, MCP and stdio are unaffected, and stdio MCP gains no tool. Remote MCP (remote MCP, off by default) offers `experience.submit_events` to a credential with the `experience:write` scope, through the same service, quotas, idempotency and run-ownership rules as `POST /v1/experience/events`; see the [remote MCP runbook](remote-mcp.md).
- Each agent token needs a stable `actor_id`. A token without one cannot submit (`403 actor_required`) and cannot read runs. Distinct tokens for the same actor share that actor's scope. Rotating a token keeps its actor ID.

## Submit events

`POST /v1/experience/events` with an agent bearer token. The body is a batch, at most 100 events and 1 MiB:

```json
{ "schema_version": 1, "events": [ { "...": "ExperienceEnvelopeV1" } ] }
```

[`schemas/experience-envelope.schema.json`](../../schemas/experience-envelope.schema.json) is the structural contract. [`examples/banking/experience/native-batch.json`](../../examples/banking/experience/native-batch.json) is a synthetic example. Event types are `run.started`, `knowledge.retrieved`, `knowledge.used`, `tool.completed`, `human.corrected`, `human.flagged` and `run.completed`. Outcomes are `success`, `failure`, `cancelled` and `unknown`. The server assigns workspace, actor, `received_at` and the event UUID. A client cannot supply them.

What a client should send:

- `run.started` carries `agent_version`, `model`, `tool_config_version` and `active_revision` in `attributes`. Anything not reported is stored and shown as `unknown`. The service does not invent it.
- `knowledge.retrieved` and `knowledge.used` carry up to 20 `knowledge_refs` (`kb://` URI plus release SHA, or `unknown`). A reference records what the client says it observed. It is not proof that the knowledge was used.
- `human.flagged` (ADR 0025) is the thin Andon signal: the agent saw the person re-ask, show frustration or say the knowledge was wrong or missing. It requires `flag_reason` (`frustration`, `re_ask`, `knowledge_wrong` or `knowledge_missing`) and carries nothing else: no text, no knowledge references, no outcome. `flag_reason` on any other type is `invalid_field`, and a flag without one is `missing_field`. Discovery attributes a flag to the knowledge the run retrieved or used. Remote MCP also offers it as the `knowledge.flag` tool, and `sdk/go/akf` as `Run.Flag`; both go through this same service. The scrape endpoint counts flags in `akf_experience_flags_total{reason,status}`.
- `run.completed` may carry an `outcome` and an independent task check: `attributes.check_ref` plus `attributes.check_outcome`. With both present the run outcome comes from the check and `outcome_source` is `independent_check`. The factory stores the reference and does not verify the check. With only an `outcome` the source is `agent_reported`. With neither the outcome is `unknown`. The absence of an error is never success.
- Order comes from `sequence`, then `occurred_at`, then event type, then `client_event_id`. Delivery order does not matter.

### Response and failure contract

| Situation | Result |
|---|---|
| Batch accepted | `200` with `batch_id`, `counts` and one receipt per event: `receipt_id`, `event_id`, `status` (`accepted`, `duplicate` or `rejected`) and a `reason` code. |
| Invalid event inside a valid batch (unknown field or schema version, bad range, secret, future timestamp, run owned by another actor) | `200`. That event is `rejected` with a reason code. The valid events in the same batch are stored in the same transaction. This is documented partial processing. Rejected input is never stored. |
| Same `client_event_id` and same content | `duplicate`, with the original receipt ID. Nothing is written or counted again. |
| Same `client_event_id`, different content | `409 idempotency_conflict`. Nothing from the batch is stored. |
| Malformed envelope, duplicate JSON key, unsupported batch version, zero or more than the allowed events | `400 invalid_batch`. Nothing is stored. |
| Body over the byte limit | `413 payload_too_large`. The limit applies before decoding. Nothing is stored. |
| Rate limit exceeded | `429 rate_limited` with `Retry-After`. Nothing is stored. Duplicates do not use quota, so the same batch can be retried. |
| Request cancelled or store unavailable | `503 request_cancelled` or `503 store_unavailable` with `Retry-After`. Retry with the same event IDs. A retry is counted once. |
| Ingestion disabled | `503 experience_disabled`. |
| Missing actor or wrong role | `403`. Only agent credentials submit. |

Errors have the form `{"code","message","request_id"}`. Messages are fixed text and never echo input. Reason codes: `malformed_json`, `unknown_field`, `invalid_field`, `missing_field`, `unsupported_schema_version`, `timestamp_future`, `timestamp_expired`, `secret_detected`, `text_too_long`, `run_not_available`, `trace_not_available`, `run_event_limit`, `run_owner_unmapped` and the accepted-with-note `correction_text_dropped`.

A rejected event reserves nothing, so a corrected resubmission with the same ID is accepted.

### Ownership

The first actor to submit a run owns it. Events for a run owned by another actor, a run whose imported trace belongs to another actor, or a `trace_id` already used by another actor are rejected with an opaque reason. The same run ID in another workspace is an independent run. Run IDs and trace IDs are correlation keys, not credentials.

## Read runs

| Route | Who | Notes |
|---|---|---|
| `GET /v1/experience/runs?cursor=&limit=` | agent (own runs), curator (workspace) | Stable `(created_at, run_id)` cursor, at most 100 per page. |
| `GET /v1/experience/runs/{run_id}` | agent (own run), curator | Another actor's run answers `404`, the same as a missing run. |
| `GET /v1/experience/stats` | curator | Counts, outcome coverage including `unknown`, and process counters. |

A run summary has no free text: status, completeness and `missing` events, outcome and `outcome_source`, versions, token and tool counts, observed knowledge revisions and conflict flags. `completion_conflict` means two completions disagree. The earliest in canonical order stays terminal and consumers must not treat that run as a clean signal. A run with no `run.completed` is `in_progress`, never successful.

## Operator import

```bash
kfactory experience import --config examples/banking/config.yaml \
  --format native|otel-json --file batch.json
kfactory experience stats --config examples/banking/config.yaml
```

The import uses the trusted local config: `traces.operator_actor_id` is the audited operator and `traces.run_owners` delegates each run to an owning actor. A run with no owner binding is rejected with `run_owner_unmapped`. Imports use the same validation as HTTP, are exempt from the per-actor quota, are idempotent, and write an `experience-import` audit record with counts only. The file must be a regular file with no symlink components, at most 1 MiB. `otel-json` reads an OTLP/JSON trace export. The service does not expose OTLP.

### OpenTelemetry GenAI mapping (pinned)

| Source | Result |
|---|---|
| `gen_ai.operation.name = invoke_agent` | `run.started` at span start and `run.completed` at span end. |
| `gen_ai.operation.name = execute_tool` with `gen_ai.tool.name` | `tool.completed` with duration from span times. |
| `gen_ai.operation.name = retrieval` with `akf.knowledge.uris` and `akf.knowledge.release_sha` | `knowledge.retrieved`, or `knowledge.used` when `akf.knowledge.used` is true. |
| Any other operation (`chat`, `embeddings`, ...) | Unsupported span, counted. |
| Span status ERROR, OK, UNSET | `failure`, `success`, `unknown`. `akf.outcome` overrides. `akf.check.ref` and `akf.check.outcome` supply an independent check. |
| Run ID | `akf.run.id` on the span or resource, else `gen_ai.conversation.id`, else the trace ID. |
| Versions, task | `gen_ai.agent.version` or resource `service.version`, `gen_ai.request.model`, `akf.tool_config.version`, `akf.knowledge.active_revision`, `akf.task.kind`, `gen_ai.usage.*_tokens`. |

Prompt, completion, message and tool-argument attributes are never read. Every attribute outside this table is counted, not copied. Events get deterministic IDs and per-run sequences by time, phase and span ID, so re-importing the same export is a no-op.

## Privacy guide

- Stored per event: typed identifiers, enumerated outcomes, counts, durations, allowlisted version attributes and knowledge references. There is no prompt, completion, transcript, tool-argument or raw-payload column.
- Unknown fields and attributes are rejected rather than stored. Strings are scanned with the secret rules before the pattern checks, so an alphanumeric key cannot pass as an ID.
- Correction text exists only when `allow_correction_text` is true. It is capped at 2048 bytes, rejected if it contains a credential, and has emails, phone numbers, card numbers and IBAN-shaped values replaced. It is untrusted data: it is never returned by any HTTP route, never evidence, and never executed. Without the opt-in the event is stored without the text and its receipt carries `correction_text_dropped`. The idempotency digest is the same either way.
- Rejected input is never persisted. A rejection stores a reason code only, with no client ID or digest. A secret rejection also appends a redacted audit record naming the rule.
- A digest is not anonymous. Low-entropy content can be confirmed by guessing, so treat receipts as personal data under the same deletion policy.
- Retention: event content, links and summaries expire at `received_at + retention`. `kfactory retain` and the worker retention pass delete them and audit counts. Content-free receipts last twice as long by default. A retry after content expiry reports `duplicate` and does not restore content. Historical events older than the retention window are rejected (`timestamp_expired`). A summary lives as long as its newest event. If part of a run's events expired, a later event produces a summary of the surviving events marked incomplete. Protect database backups with the same retention controls.
- Metrics are process-local counters (accepted, duplicate, rejected by reason, unknown outcome) plus stored-row counts. They have no run, actor or payload labels.

## Enable

The tables `experience_events`, `experience_knowledge_links`, `experience_run_summaries` and `ingestion_receipts` (forced row-level security) and the columns `agent_runs.outcome` and `agent_runs.outcome_source` are part of the baseline schema. A run with no recorded outcome reads as `unknown` and `none`, never success. To turn ingestion off, set `experience.enabled: false`.

1. Apply the schema with the installer connection (`factoryd` does this on start when `AKF_INSTALLER_DATABASE_URL` is set). Grants refresh at the same time.
2. Give agent tokens stable `actor_id` values and, for operator imports, `traces.run_owners` bindings.
3. Set `experience.enabled: true` and restart. Verify with `kfactory experience stats`.

## For downstream stages

`internal/experience` is the integration boundary for learning discovery, feedback classification, procedure mining, execution replay, learning metrics and remote MCP: `Store.ListEvents` (cursor over `(received_at, id)`, which is arrival order), `Store.ListLinks`, `Store.GetRun`, `Store.ListRuns`, `Store.Backlog` and `Reduce`. Consumers keep their own checkpoint, de-duplicate by event ID and treat `CorrectionText` as untrusted. Ingestion does not call them. They poll the cursor.

Learning discovery is the first consumer: [Gap discovery](gap-discovery.md) polls the cursor with its own checkpoint in `detector_checkpoints`, re-reads every touched run and de-duplicates by event ID.

Feedback classification is the consumer of `human.corrected` text: `feedback.Store.IngestCorrections` turns a correction that kept its stored text into feedback (one row per cited knowledge URI, at most three, keyed by the event ID so a replay or a second consumer creates nothing), and `kfactory feedback ingest` and discovery both call it. A correction event carries no references of its own, so the cited URIs come from the run's `knowledge.used` (else `knowledge.retrieved`) links, as learning discovery reads them. Without `experience.allow_correction_text` there is no text and nothing is ingested. See [Human feedback](../operations-guide.md#human-feedback-kf-29).
