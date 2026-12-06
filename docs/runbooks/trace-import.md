# Import and link a trace

Traces are stored per workspace after sanitization. A gap or agent run links
one with a `trace:<uuid>` reference in `trace_ref`.

## Configure

Configure optional stable actor IDs for bearer credentials and stdio. A
credential without an actor ID can still submit trace-free reports. Restrict
the trace import config and application database credential to the trusted
local operator.

## Import and link

Use a trusted workspace config with an operator actor and an explicit owner
binding for each run. The example [banking config](../../examples/banking/config.yaml)
binds `run-qe-1` to `banking-qe`.

```bash
kfactory traces import --config examples/banking/config.yaml \
  --file examples/banking/tests/trace.json --run-id run-qe-1
```

Run the command on Linux or macOS. Use a regular file under a path with no
symlink components. Use a physical path if the usual path passes through a
macOS symlink such as `/tmp`. The input limit is 1 MiB. The importer accepts a
JSON transcript with a `turns` array or an array of flat GenAI attribute maps
with `gen_ai.prompt`, `gen_ai.completion` and `gen_ai.human` entries. It discards
recognized sensitive fields, redacts detected credentials and common contact
details in text, and rejects malformed or ambiguous input. Use synthetic
traces or review text before importing it. Redaction covers known patterns.

Set a new gap's `trace_ref` to the single `trace:<uuid>` line the command prints.
Submit with the matching `agent_run_id` as the configured owner, or use a
configured trusted curator. HTTP gap intake is available at
`POST /v1/gaps` with a bearer credential. A malformed reference returns 400.
Missing, expired and out-of-scope references all return the same 404.
The canonical investigation uses sanitized human turns when the persisted
link still checks out. If it expires before preparation, the attempt records
`unavailable` and continues. The retention workflow deletes expired trace
payloads using the expiry calculated from workspace retention at import.

For a local end-to-end acceptance run with PostgreSQL and Temporal, run
`go test ./internal/demo -run Test23RestartDuringBankingReviewAndReplay -count=1`.
The fixture imports a trace, links its ID, checks the canonical attempt,
replays history and verifies the proposal through the release loop.
