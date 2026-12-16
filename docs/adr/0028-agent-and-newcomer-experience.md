# ADR 0028: Agent and newcomer experience

**Status:** Accepted, except section 6, which is proposed  
**Date:** 2026-12-16

## Context

An independent review on 16 December 2026 followed the getting-started guide
on `main` after ADR 0027 and drove `factoryd -mcp` with a JSON-RPC client. It
found six failures before a first search and a tool contract that asks a model
for values it does not keep. Among them:

- the documented stdio client configuration exits, because `factoryd -mcp`
  migrated as the app role;
- every stdio process bound the HTTP port, so a second client exited;
- an unpublished workspace answered every read with an empty success;
- local mode accepted gap reports that nothing would ever investigate;
- schema errors did not name the field, and the gap categories had no
  "missing knowledge";
- the write tools required run IDs, idempotency keys and release SHAs;
- dotted tool names, which some clients and model APIs refuse;
- 32 KB of `tools/list`, most of it output schemas, and responses that were
  mostly envelope.

None of the fixes below relaxes an evidence, approval, isolation, redaction or
publication-control gate.

## Decision

### 1. The stdio process is an agent's tool, not a server

`factoryd -mcp` does not migrate unless `AKF_INSTALLER_DATABASE_URL` is set,
and a missing schema stops it with "run kfactory init". It serves the HTTP API
only with `-http`. Compose's `factoryd-mcp` passes `-http`.

### 2. Reads say when nothing is published

Search, context and list carry the warning `no-active-release` when the
workspace has no active release. The status stays 200: an empty answer is
correct, but it is no longer silent.

### 3. Local mode says gaps are not investigated

In local mode factoryd starts no investigation. A gap report answers with
`investigation: not_run` and a note that the operator reads it with
`kfactory gaps list`; elsewhere it answers `investigation: queued`. The local
evidence rule is unchanged: every stable page cites a pinned `contract` or
`policy` source. The project owner chose to keep it and to explain it.

### 4. The MCP tool contract

- Tool names use underscores (`knowledge_search`, `knowledge_context`, ...).
  The MCP specification allows dots, but some clients filter them and some
  model APIs accept only `[a-zA-Z0-9_-]`. This renames every tool; clients
  and `sdk/go/akf` move together.
- The server sends instructions (start with `knowledge_context`, when to
  report a gap) and annotations: read tools are read-only; report tools are
  additive and closed-world.
- Write tools default what the server knows: the run ID (the stdio process,
  or per actor and UTC day on the remote endpoint), the task kind, an
  idempotency key derived from the report's content, the feedback revision
  (the active release) and a flag's sequence and time. A value the caller
  sends still wins. `knowledge_submit_feedback` takes `uri` and
  `knowledge_flag` takes `agent_run_id`; the older names still work.
- A schema error names the declared field and a fixed reason
  (`field=summary reason=required`), from the tool's schema only. An
  undeclared argument is reported without its name, and no value is echoed.
  An invalid category or severity lists the allowed values.
- `missing-knowledge` is a gap category.
- `knowledge_get` answers a missing item with the tool error `not_found`.
- The read tools' text content is compact Markdown with each piece of
  knowledge text inside a hash-delimited untrusted block. The full typed
  result stays in `structuredContent`, which `sdk/go/akf` reads. The published
  output schema is a short object schema; the shapes are in the documentation.

### 5. Deployment

- `mcp.http.auth.group_agents` admits a verified subject as an agent when one
  of its identity-provider groups is listed, with the actor ID
  `oidc-<subject>` (as `identity.oidc.group_roles` does for `/v1`). A new
  agent needs a group membership, not a config change and a restart.
- The default `mcp.http.tool_calls_per_minute` is 300 (was 60).
- Each batch job kind polls in its own loop, so a slow source sync does not
  delay the others. The lease fences the claim and the outcome, not the
  job's own writes, so every job body stays idempotent.

### 6. Proposed: a middle tier between local mode and the GitHub App

Local mode has no curator, and the full loop needs PostgreSQL, Temporal,
`factory-worker`, `factoryd` and a GitHub App. A team that wants pull
requests but cannot install an App has no step in between. Proposed:

- a forge that opens pull requests with a fine-grained repository token
  (contents and pull requests write, no administration), with the same
  "never merges" rule and the branch ruleset check the App path runs;
- `kfactory curate --run`, which runs one investigation in-process the way
  `kfactory index --run` validates a release, so the curator works without
  Temporal for a single operator.

This is not implemented. It needs a threat-model review of the token's reach
(a token is broader than an App installation) before it is accepted.

## Consequences

- Clients configured with the dotted names must switch to the underscore
  names. The changelog says so under **Changed**.
- A model reading the text content no longer sees policy and ranking versions,
  byte spans or the estimator; programs read them from `structuredContent`.
- A report sent without `client_event_id` twice is one gap. Two genuinely
  different reports with the same text from one run are also one gap.
