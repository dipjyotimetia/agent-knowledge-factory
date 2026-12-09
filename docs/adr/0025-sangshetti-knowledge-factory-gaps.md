# ADR 0025: Adopt selected gaps from the Sangshetti knowledge-factory design

**Status:** Proposed  
**Date:** 2026-12-09  
**Relates to:** [ADR 0001](0001-scope.md), [ADR 0005](0005-orchestration.md), [ADR 0009](0009-non-skill-auto-merge.md), [ADR 0011](0011-production-embeddings-and-process-binding.md), [ADR 0014](0014-tagged-objects-restricted-by-default.md)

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
| Prove before publish | Retrieval gate, optional KF-35 execution replay, publication receipts |
| Knowledge as reviewed Markdown / skills | Git SoT, OKF + Agent Skills (ADR 0001, 0002) |
| Connectors | SharePoint first wiki (ADR 0010); hardened transport and ACL tags (ADR 0014) |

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
feeds the existing gap or experience path without requiring a full
`knowledge.report_gap` payload.

- Fit: post–KF-38 agent-surface polish (`internal/mcpserver`, `internal/gaps`
  or `internal/experience`).
- Does not add a nightly full-chat reader (see Reject).

#### 2. Finding taxonomy and recurrence / support scoring — size M

Classify curator and learning findings as Workflow, Domain, Standard work,
Memory (in the article sense: prefs/facts), or Dropped. Score support the way
the reference `checks.py` does (multiple people, flag, shared-visible source)
before shared knowledge is proposed; keep writing only when a pattern recurs.

- Fit: extends learning discovery (KF-27 / KF-30) and curator quality gates
  (`internal/learning`, `internal/curator`).
- "Memory" here labels a finding kind. It does not create a personal preference
  store (see Reject). Non-skill Git pages stay governed by ADR 0009.

#### 3. Paired old / new LLM-judge replay — size L

Opt-in comparative prove for knowledge edits: replay past cases with the old
and new setup, judge whether the person would still have to intervene, keep
only on a clear gain. Borrow the reference `replay.py` shape (paired scores,
one-sided confidence bound, rest-cases must not regress, untestable → human),
not LangSmith experiments.

- Fit: after KF-35 maturity, beside fixture/model execution replay
  (`internal/evaluations/replay`). Off by default; expensive runs need an
  operator or approver gate before spend.
- Model and HTTP I/O stay in Temporal activities (ADR 0005).

#### 4. Standard-work always-on skill convention — size S

Adopt a knowledge-repo convention `skills/standard-work/SKILL.md` (or equivalent)
for short rules that every agent of the workspace should always load, and teach
`knowledge.context` / agent instructions to include it when present.

- Fit: knowledge schema / retrieval convention; no new service.

### Reject or defer (conflict with existing decisions)

| Item | Disposition | Why | Revisit when |
|---|---|---|---|
| LangSmith tracing and Context Hub as knowledge store | **Reject** | ADR 0011: OTLP only; Git is SoT (ADR 0001/0002). Secrets and chat text must not leave on that path by default. | A separate ADR accepts a third-party trace backend; Git remains SoT for approved knowledge |
| Nightly reader of every chat | **Defer / avoid** | Article itself calls it token-expensive. AKF already catches via gaps, feedback and sanitised experience. | Catch recall is measured low and a **sampled** reader with a hard token budget is designed |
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

- Flag spam if the thin signal has no rate limit or recurrence filter.
- Taxonomy drift if "Memory" findings are mistaken for a personal memory product.
- LLM-judge replay cost and flakiness; must stay opt-in and budgeted.
- Standard-work loaded into every context increases prompt size; keep the skill
  short (the reference caps rule count).

### What does not change

- Skills still need human sign-off; non-skill auto-merge stays opt-in (ADR 0009).
- Publication control stays operator CLI only.
- No LangSmith, Langfuse or Context Hub integration.
- Workspace RLS and one-process binding stay (ADR 0011, 0014).

## Alternatives considered

| Alternative | Why not |
|---|---|
| Adopt the reference stack wholesale (Deep Agents + LangSmith + Context Hub + LangMem) | Conflicts with ADR 0001, 0002, 0005 and 0011; weaker tenancy and publication control than AKF already has |
| Do nothing | Leaves the Andon ergonomics and finding taxonomy gaps that the comparison ranked highest among non-conflicting items |
| Nightly full-chat reader instead of Flag + experience | High token cost for large teams; the article warns against it; experience and gaps already provide a scalable catch path |
| Implement Yokoten before taxonomy and prove | Needs a multi-workspace product decision first; premature against ADR 0011 |

## Implementation note

This record is **Proposed**. No code changes ship under it until the status
moves to Accepted (or individual decisions are accepted in a follow-up). Each
adopted item should be its own change set with tests in the packages named
above.
