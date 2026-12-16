# ADR 0025: Adopt selected gaps from the Sangshetti knowledge-factory design

**Status:** Accepted for items 1, 2 and 4 and the statistics slice of item 3; the judged-replay wiring of item 3 remains Proposed (see Update)  
**Date:** 2026-12-09  
**Relates to:** [ADR 0001](0001-scope.md), [ADR 0003](0003-security-boundary.md), [ADR 0005](0005-orchestration.md), [ADR 0007](0007-streamable-http-mcp.md), [ADR 0009](0009-non-skill-auto-merge.md), [ADR 0011](0011-production-embeddings-and-process-binding.md), [ADR 0013](0013-control-api-identity.md), [ADR 0014](0014-tagged-objects-restricted-by-default.md), [ADR 0016](0016-retention-pruning-legal-hold-erasure.md), [ADR 0024](0024-graph-expansion-retrieval.md)

## Context

On 9 Dec 2026 Himanshu Sangshetti published a LangChain-oriented design for a
knowledge factory, with a reference implementation:

- Article: [How To Build A Knowledge Factory For Agents Using LangChain](https://himanshusangshetti.com/blog/how-to-build-a-knowledge-factory-using-langchain/)
  (builds on [How To Build A Knowledge Factory](https://himanshusangshetti.com/blog/how-to-build-a-knowledge-factory/), 6 Dec 2026)
- Reference repo: [Himanshu-Sangshetti/knowledge-factory](https://github.com/Himanshu-Sangshetti/knowledge-factory)
  (notably `SETUP.md`, `src/knowledge_factory/{curator,checks,replay,loop,reader,memory,people,mcp_server}.py`)

The design maps Toyota Production System ideas onto agents: Andon (Flag +
nightly chat reader), Kaizen (curator), Jidoka (replay prove), Yokoten (share
across teams), plus personal memory with LangMem "dreaming", four knowledge
tiers (company → team → member → agent), and storage in LangSmith Context Hub.

A read-only comparison against this repository (main at `0a7f5f3`, including
merged Phase 6 / [ADR 0011](0011-production-embeddings-and-process-binding.md))
showed that Agent Knowledge Factory already covers the durable factory loop:

| Article idea | Already in AKF |
|---|---|
| Fast / slow loops | MCP/HTTP intake; Temporal schedules and workflows (`docs/runbooks/temporal.md`) |
| Agents do not edit knowledge | MCP has no Git write; curator opens PRs; skills stay human-signed (ADR 0009) |
| Curator investigates evidence + connectors | `internal/curator`, `InvestigateGapWorkflow`, GitHub/Notion/Slack/SharePoint |
| Prove before publish | Retrieval gate, optional execution replay, publication receipts |
| Knowledge as reviewed Markdown / skills | Git SoT, OKF + Agent Skills (ADR 0001, 0002) |
| Connectors | SharePoint first wiki (ADR 0010); hardened transport and ACL tags (ADR 0014) |
| Flag / human correction signal | `human.corrected` experience event, `knowledge.submit_feedback`, steering mining (ADR 0009 §6); `human-correction` candidates at 2 distinct runs |
| Finding kinds and recurrence | `feedback.Kind` (durable vs preference/context/exception), `learning.Kind`, `learning.Evaluate` (distinct runs, distinct actors, score), gap outbox quota |
| Paired old/new replay | execution replay: baseline vs candidate, balanced arm order, repetitions, live model runner, case-resampled bootstrap interval, unavailable when not judgeable |

Decisions of 2 Dec 2026 still constrain the stack: SharePoint as the first wiki
connector; non-skill auto-merge opt-in with skills always human-signed; embeddings
and pgvector; one process per workspace; OTLP only — no Langfuse or LangSmith
(ADR 0011 decision 6).

The comparison ranked eight follow-ups. Four are worth adopting. Four conflict
with those decisions or with scale and are rejected or deferred here.

## Decision

### Adopt (when approved)

#### 1. Lightweight Flag / frustration Andon signal — size S

Add a thin chat-time signal for frustration, re-ask, or "knowledge wrong", that
feeds the existing experience path without requiring a full
`knowledge.report_gap` payload.

- Fit: Remote MCP agent surface. A new experience event type `human.flagged` with an
  enumerated reason (`frustration`, `re_ask`, `knowledge_wrong`,
  `knowledge_missing`) and no free text, a thin `knowledge.flag` MCP tool on the
  remote transport, the same event on `POST /v1/experience/events`, and an SDK
  helper. A flag carries no knowledge references of its own: the detector
  attributes it to the knowledge the run cited, as for a correction. It
  becomes a gap only through learning discovery (own kind `human-flag`, threshold
  3, at least 2 distinct actors whatever the workspace default, counted once
  per run, existing outbox quota). It never calls gap intake directly. Stdio
  gains no tool, as for experience ingestion.
- Abuse floor: a flag is the agent's own inference about a person, weaker
  than `human.corrected`, so its kind has its own actor floor and threshold.
  Rate limits are the existing ones: per-actor per-minute experience quota,
  per-run event cap, the `/v1` and remote MCP per-actor limiter (ADR 0013), the
  rolling window and the daily gap quota.
- Catch recall (of runs with a human correction, the share that also carried
  a flag) is reported in learning metrics as a detail of the human correction
  rate, so the nightly-reader revisit trigger below is measurable. Flag-to-gap
  conversion and flag precision are a follow-up.
- Does not add a nightly full-chat reader (see Reject).

#### 2. Finding taxonomy and recurrence / support scoring — size M

Classify curator and learning findings as Workflow, Domain, Standard work,
Preference, or Dropped. Score support the way the reference `checks.py` does
(multiple people, flag, shared-visible source) before shared knowledge is
proposed; keep writing only when a pattern recurs.

- Fit: extends learning discovery and procedure mining and curator quality gates
  (`internal/learning`, `internal/curator`).
- Kinds and support are derived, read-only labels on learning candidates in
  the first change. They do not change eligibility until a separate
  `learning.min_support` setting (default 0) is turned on. Support orders work
  and is not a probability.
- The kind is named `preference` (matching `feedback.KindUserPreference`), not
  "memory", which ADR 0009 uses for non-skill Git pages. It labels a finding
  and does not create a personal preference store (see Reject).

#### 3. Paired old / new LLM-judge replay — size L

Add an advisory judged comparison beside execution replay. First slice: the pure
decision function only. Each case is collapsed to improved, regressed or tied
(majority over repetitions), and the decision is an exact one-sided sign test
(McNemar's exact form) on the discordant cases at α = 0.05: with b improved and
c regressed, p = P(X >= b | n = b + c, 1/2). It needs at least 5 discordant
cases (5 improved and 0 regressed gives p = 0.031; 4 of 4 is 0.0625; with one
regression it takes 7 of 8, p = 0.035), zero regressions on critical cases, and
answers `human` when undecidable and `unavailable` on any invalid trial. Zero
regressions in n rest cases bounds the regression rate only at about 3/n (95%,
rule of three); the decision states that bound and does not claim
non-inferiority from a handful of cases.

The reference `replay.py` t-bound is not adopted: it pools repetitions as
independent observations, keeps on zero variance, uses an anti-conservative t
lookup on 0/1 scores and fails open on an unparseable verdict.

Later slice (still Proposed): a judge behind `curator.Completer`, blind to
arm, a different model from the runner, strict verdict parsing with an invalid
trial on anything else, both orders run if it is ever pairwise, and calibrated
against human labels before any verdict is shown. Judged results are advisory
evidence for the human reviewer: they never gate a release, never feed
`replay.Decide`, never satisfy `replay.Proves`, never verify a gap and never
arm auto-merge. Cases are an operator-curated, digest-pinned dataset built from
sanitised traces; chats are not harvested. Stored rows hold verdicts, counts
and digests only.

- Fit: beside fixture/model execution replay (`internal/evaluations/replay`).
  Off by default; spend approval is an operator CLI action
  (`kfactory replay ... --live`), never an MCP or HTTP tool.
- Model calls run where live execution replay runs today: the operator CLI and the
  publication gate loop, never in workflow code (ADR 0005), each call reserved
  against a budget before it is made.

#### 4. Standard-work always-on skill convention — size S

Adopt a knowledge-repo convention `skills/standard-work/SKILL.md` for short
rules that every agent of the workspace should always load, and let
`knowledge.context` include it on request when present.

- The item is served with reason `standard`, keeps `untrusted_content` and the
  standing notice unchanged (a retrieval result never asserts that it is an
  instruction), is capped (10 rules, 1.5 KiB) by a publication validator, is
  charged to the token budget first and omitted with a warning when it does
  not fit, obeys the same visibility statement as any item (ADR 0014), is part
  of the retrieval config digest, and is excluded from experience knowledge
  refs so it does not become an entity of every failed run. It is opt-in
  (`SEARCH_STANDARD_WORK_URI`, which names the skill's URI, default off; like
  every retrieval setting it is an environment variable) and per request
  (`include_standard_work`), so a multi-call agent pays for it once.
- Pinning it into a system prompt is the agent operator's choice, made once
  by setting `IncludeStandardWork` on one `sdk/go/akf` context call. Curator prompts that include it wrap it with
  `curator.UntrustedBlock` like any other knowledge excerpt.
- It lives under `skills/`, so it is never auto-merged (ADR 0009) and stays
  under CODEOWNERS; a curator proposal that touches it is forced to high risk.
- Fit: knowledge schema / retrieval convention; no new service.

### Reject or defer (conflict with existing decisions)

| Item | Disposition | Why | Revisit when |
|---|---|---|---|
| LangSmith tracing and Context Hub as knowledge store | **Reject** | ADR 0011: OTLP only; Git is SoT (ADR 0001/0002). Secrets and chat text must not leave on that path by default. | A separate ADR accepts a third-party trace backend; Git remains SoT for approved knowledge |
| Nightly reader of every chat | **Defer / avoid** | Article itself calls it token-expensive. AKF already catches via gaps, feedback and sanitised experience. Catch recall is defined and reported in learning metrics as part of item 1. | Catch recall is measured low and a **sampled** reader with a hard token budget is designed |
| Personal memory JSON + LangMem dreaming | **Defer** | Conflicts with AKF's use of "memory" for non-skill Git pages (ADR 0009) and with the no-LangSmith stack. Prefs/facts need a first-class store and privacy review, not Context Hub `memory.json`. | Product asks for cross-session personal prefs with retention, redaction and tier rules of their own |
| Yokoten auto-offer across teams / workspaces | **Defer** | One process per workspace (ADR 0011). No cross-workspace skill offer graph exists. Authz tags narrow *within* a workspace (ADR 0014); they are not a company→team→person→agent inheritance DAG. | A multi-workspace org product is deliberately scoped, with explicit approval and no private leak upward |

## Consequences

### If accepted and implemented

- Chat agents get a cheaper Andon path; unflagged pain can still arrive through
  experience without reading every transcript nightly.
- Curator and learning output become easier to review (named kinds + support
  score) without loosening grounding.
- Skill-heavy edits can gain a prove path closer to the article's Jidoka, without
  replacing the retrieval release gate.
- Standard-work rules become an explicit, reviewable always-on skill.

### Risks

- Flag spam. Control: the flag is an experience event under the existing
  per-actor quota and run cap, counted once per run, with its own threshold of
  3 and a floor of 2 distinct actors, and it reaches gap intake only through
  the discovery outbox and its daily quota (item 1).
- Taxonomy drift if preference findings are mistaken for a personal memory
  product. Control: the kind is named `preference`, not "memory", and is a
  read-only label.
- LLM-judge replay cost and flakiness. Control: opt-in, operator `--live`
  approval, each call reserved against the budget ledger before it is made.
- Standard-work loaded into every context increases prompt size. Control: the
  publication validator caps it (10 rules, 1.5 KiB; the reference caps rule
  count at 10 in `checks.py`, `LIMITS`), it is charged to the token budget and
  sent only on request.
- An always-on skill is the highest-value injection target in the repository.
  Control: human sign-off, CODEOWNERS, no auto-merge (ADR 0009) and forced high
  risk on any proposal that touches it; it is still served as untrusted.
- Judge verdicts mistaken for proof. Control: labelled advisory, excluded from
  `Decide` and `Proves`, never a gate.

### What does not change

- Skills still need human sign-off; non-skill auto-merge stays opt-in (ADR 0009).
- Publication control stays operator CLI only.
- No LangSmith, Langfuse or Context Hub integration.
- Workspace RLS and one-process binding stay (ADR 0011, 0014).
- No approval or spend control is exposed on MCP or HTTP.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Adopt the reference stack wholesale (Deep Agents + LangSmith + Context Hub + LangMem) | Conflicts with ADR 0001, 0002, 0005 and 0011; weaker tenancy and publication control than AKF already has |
| Do nothing | Leaves the Andon ergonomics and finding taxonomy gaps that the comparison ranked highest among non-conflicting items |
| Nightly full-chat reader instead of Flag + experience | High token cost for large teams; the article warns against it; experience and gaps already provide a scalable catch path |
| Implement Yokoten before taxonomy and prove | Needs a multi-workspace product decision first; premature against ADR 0011 |

## Implementation note

Each adopted item is its own change set with tests in the packages named
above, in the order item 2 (labels), item 1 (flag), item 4 (standard work),
item 3 (statistics slice). The judged-replay wiring of item 3 waits for a
calibrated, operator-curated dataset.

## Update (2026-12-09)

A review of this record against the code found that it understated what AKF
already had (the three rows added to the "Already in AKF" table), cited the
wrong ticket for the agent surface (the banking showcase is a test harness; the agent
surface is remote MCP, ADR 0007), and misplaced live replay: ADR 0005 says
publication is not an activity, and live execution replay runs in the lease-fenced
publication loop and the operator CLI. The record was amended as above and
accepted for items 1, 2 and 4 and for the statistics slice of item 3. The
judged-replay wiring (judge, dataset, persisted verdicts) remains Proposed and
needs its own acceptance.
