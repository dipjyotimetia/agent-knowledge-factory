# ADR 0023: Simplification within the hard rules

**Status:** Accepted for sections 2 to 5; section 1 (Temporal) implemented by [ADR 0027](0027-simpler-runtime-for-v0.1.md)  
**Date:** 2026-12-08

## Context

The architecture review behind PR #89 suggested five redesigns for a
self-hosted, single-tenant install:

1. drop Temporal;
2. remove RLS and the workspace concept;
3. merge the credential systems;
4. merge the learning and replay modules;
5. collapse the stop-serving mechanisms.

PR #89 left all five out, because each one conflicts with an AGENTS.md hard
rule (Temporal activities for I/O, workspace-isolation gates, publication
control, evidence gates). This record maps what each redesign would actually
remove. For each one it proposes a smaller change that gets most of the
simplification and keeps every gate. Every figure below comes from reading the
code at `df2f34c`.

## Findings and decisions

### 1. Temporal: keep it for the review wait, move batch jobs to a Postgres job loop

**What is there.** `cmd/factory-worker/main.go` registers six workflows. Only
`InvestigateGapWorkflow` has a timer or a signal
(`internal/workflows/investigate.go:103,138-145`). The other five are cron batch
jobs: Drain, Retain, Reembed, DiscoverLearning and SyncSources. Each is one
activity, or a cursor loop over activities.

**What it costs.**
- About 100 LOC in `main.go:428-528` diff Temporal Schedules against config and
  handle `AKF_PAUSE_INTAKE`.
- About 225 LOC (`investigation/start.go`, `recovery.go` and `pollInvestigations`)
  keep `investigation_attempts` in agreement with Temporal's view.
- Compose needs three extra services.

**Why not drop it.** Even the review wait mostly reads Postgres
(`Store.ReviewClock`, and the persisted `proposal-decline-requested`). So
removing Temporal entirely is possible, but it is a rewrite of the one
workflow ADR 0005 exists for, and it would replace a proven durable-retry
engine with home-grown code.

**Decision.**
- Keep `InvestigateGapWorkflow` on Temporal.
- Move the five batch workflows to one lease-fenced `scheduled_jobs` loop,
  like `pollPublications`:
  - Columns: workspace, kind, `next_run_at`, cursor, `lease_until`, lease token,
    paused.
  - Claim rows with `FOR UPDATE SKIP LOCKED`.
  - The loop calls the existing activity methods. `AKF_PAUSE_INTAKE` becomes a
    check in that loop.
- Reword the hard rule to: "model calls and HTTP I/O run in Temporal
  activities or in lease-fenced worker loops, never in workflow code". That is
  already how publication works (ADR 0005).
- Estimated change: about −360 production LOC and −300 test LOC, against about
  +200 LOC added, for a net of about −450.
- Removing Temporal entirely stays a separate option, with its own ADR, to be
  weighed once this has shipped.

### 2. RLS and workspaces: keep both and cut the overhead

**What is there.**
- RLS is one 81-line migration (`008_row_level_security.sql`): 79 tables
  forced, one equality policy each.
- `acl_test.go:168` already fails when a table is missing from it.
- There are no `SECURITY DEFINER` functions and no `BYPASSRLS` roles.
- Git history has no RLS bug fixes.

**Where the real complexity is.** It is not RLS. It is the about 449
app-side `workspace_id = $N` predicates and the about 80 composite foreign
keys. Removing the workspace concept would mean touching every one of them,
plus 255 transaction call sites.

**What removing RLS alone would save.** About 81 SQL lines, and it would
weaken a hard-rule gate.

**Decision.**
- Keep RLS and the workspace column.
- Set `akf.workspace_id`, the authz tags and `statement_timeout` in one
  `SELECT set_config(...), set_config(...), set_config(...)`. That saves two
  round trips per transaction (`internal/storage/postgres/db.go:140-153`).
- Merge the duplicated preamble of `WithWorkspace` and `WithWorkspaceRead`
  into one helper, so the workspace is set in one place.
- Fold the two policy loops in 008 into one table list, allowed before the
  `v0.1.0` freeze. Extend the coverage test to also check every policy's
  expression in `pg_policies`.
- Document one workspace per database as the single-tenant default in
  `docs/runbooks/one-workspace.md`. RLS then stays as defense in depth.
- Keep the app-side filters. They keep queries correct on any role, and they
  let the planner use the composite indexes.

### 3. Credentials: unify secret resolution, not identity

**What is there.** There is no single system to merge. Outbound and shared
secrets go through five parsers or resolvers that disagree with each other:

- `akfsource.ParseSecretRef`;
- the notify regex (it allows 128-character names where `ParseSecretRef`
  allows 64);
- the embeddings `CutPrefix` and the notify `CutPrefix` (the notify one
  ignores `ok`);
- the audit `envRef`.

Failure handling differs too. `sources.Credential` silently returns `""`,
embeddings and notify return an error, and audit trims whitespace.

About eight secrets bypass references and are read from fixed environment
variables: the GitHub App key and token, the model key (read twice), the
Temporal API key, the webhook secret, the metrics token and the DSNs. That
contradicts the `env:GITHUB_APP_PRIVATE_KEY` example in AGENTS.md. The YAML
`database_url` accepts a literal password.

**Why not merge inbound and outbound.** Inbound material is a verifier
(digests, JWKS, role mapping, per-request fail-closed). Outbound material is a
bearer secret presented to someone else. Merging them would widen the blast
radius and blur ADR 0013.

**Decision.** Add one `internal/secretref` package:

- The grammar stays `akfsource.ParseSecretRef`, because it is the SDK contract
  (ADR 0010). Add a `file:/abs/path` scheme for mounted Kubernetes secrets and
  the GitHub App PEM.
- One `Resolver`: trim whitespace, reject an empty value, and always return an
  error (never `""`).
- A `Secret` type that redacts in `String`, `GoString`, `LogValue`,
  `MarshalJSON` and `MarshalText`. `Reveal()` is called only at the signer or
  header.

Then:
- Move the fixed variables to references whose defaults keep today's
  behaviour, for example `publication.github.private_key_ref` defaulting to
  `env:GITHUB_APP_PRIVATE_KEY`.
- Refuse a literal DSN password outside `AKF_DEV`, and update `security.md`.
- `internal/auth` and the OIDC verifiers do not change.
- Scope: about 14 call sites in about 15 files, about −60 / +150 LOC.

### 4. Learning and replay: leave them separate, add one experience read API

**What is there.** The two modules share no types, no reducers and no tables.

- Learning is the stage before a pull request: experience, then signals, then
  candidates.
- Replay is the stage after: it trials a candidate release against fixtures.
- The only package that reads both is the read-only
  `internal/metrics/learning`.

Merging them would couple two separate lifecycles to remove almost nothing.

**Where the duplication actually is.** Three packages hand-write SQL against
`experience_events` and `experience_run_summaries`:

- `feedback/store.go:183,200`
- `learning/discovery/steering.go:100`
- `investigation/curator_scope.go:98`

**Decision.** Add a small read API to `internal/experience`, for example
`RunExists`, `ForeignRun` and `EventsForRuns`, and route those three call
sites through it. `experience` becomes the only package that knows its table
layout.

### 5. Stop-serving: keep every trigger, define "servable" once

**What is there.** Each mechanism has its own authority, and each has a
reason:

- hold (a pointer guard, not a serving gate);
- quarantine;
- `retrieval_unavailable`;
- rollback and pruning;
- withdrawal;
- the lifecycle window;
- data-access expiry;
- source revocation and restricted tags (ADR 0014);
- erasure, which works through source revocation;
- legal hold (a deletion guard only).

Merging the triggers would fold operator-only publication control into
automatic paths, and AGENTS.md forbids that.

**The real problem is at read time.**
- `sourceWithdrawnSQL + dataAccessServedSQL + lifecycleServedSQL(n)` is
  concatenated by hand at four sites, each with a different placeholder for
  "now": `index/index.go:438,632`, `index/list.go:72` and
  `index/sections.go:152`.
- The approved, stable and not-superseded checks are repeated next to them.
- The quarantine and availability checks are written twice:
  `index/reader.go:111` and `index/index.go:546`.
- Two readers bypass the shared predicates:
  - `investigation/curator_scope.go:170` (`WithdrawnPaths`) is a hand-written
    inverse. It checks source links, withdrawal and scope, but not the
    `serve_from`/`serve_until` window or data-access expiry.
  - `learning/procedure/overlap.go:42` (`PublishedSkills`) reads skill bodies
    from the published SHA. It checks only `approved` and `superseded_by`, so a
    withdrawn skill, or one whose source was revoked, can still be read. That
    text can reach the curator.

**Decision.**
- Add one SQL function in a new migration,
  `knowledge_item_servable(ws, release_id, item, at, strict)`. It ANDs
  together:
  - approved, stable and not superseded;
  - source access;
  - data access;
  - `knowledge_lifecycle_ok`;
  - `NOT knowledge_withdrawn`.
- Add one `release_servable(ws)` used by both `readScopeSQL` and
  `requireAvailable`.
- Route all four index sites through them.
- Rewrite `WithdrawnPaths` as `NOT knowledge_item_servable(...)`.
- Filter `PublishedSkills` with the same function.
- Add a test that fails when `FROM knowledge_items` appears outside
  `internal/index`, `internal/publication` and retention without the predicate.
- Leave every write path and every trigger as it is. Hold stays a pointer
  guard. State that explicitly, so a later change does not fold it into
  serving.

## Consequences

Each item is its own pull request, in this order (smallest risk first, and gate
fixes before refactors):

| PR | Change | Touches a hard rule? |
|---|---|---|
| A | `PublishedSkills` and `WithdrawnPaths` read through the shared predicate (a gate fix) | Tightens the evidence gate |
| B | `knowledge_item_servable` / `release_servable`, and the four index sites | No; read path only |
| C | `internal/secretref`, refs for the fixed variables, `file:` scheme | Tightens the secret rule |
| D | One `set_config`, one transaction preamble, one policy list | No; isolation unchanged |
| E | `experience` read API | No |
| F | `scheduled_jobs` loop for the five batch workflows, and the reworded AGENTS.md rule | Rewords the Temporal rule; needs owner sign-off |

Not adopted:
- dropping Temporal entirely;
- removing RLS or workspaces;
- merging inbound and outbound credentials;
- merging learning with replay;
- merging the stop-serving triggers.

Any of these can be proposed again in its own ADR if the smaller changes above
turn out not to be enough.

## Update (2026-12-08)

Sections 2 to 5 and PR A are implemented on one branch, with one difference
from the plan above:

- `WithdrawnPaths` is not a gate gap. It leaves expired items readable to the
  curator on purpose, so it now shares `index.WithdrawnPaths` (withdrawn
  only) with the read path instead of the full served predicate, and fails
  closed when its check cannot be decided.

Section 1 (the scheduled-jobs loop) is not started.
