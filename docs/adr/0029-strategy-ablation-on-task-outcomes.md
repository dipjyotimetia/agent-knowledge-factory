# ADR 0029: Strategy ablation on task outcomes, and what to adopt from issue #132

**Status:** Accepted (advisory tooling; no default changes)
**Date:** 2026-12-20
**Relates to:** [ADR 0024](0024-graph-expansion-retrieval.md) (graph expansion), [ADR 0025](0025-external-knowledge-factory-design-gaps.md) (keep statistics), [ADR 0027](0027-simpler-runtime-for-v0.1.md) (which removed the keep statistics; amended here)

## Context

Issue #132 is a research epic: show with reproducible evidence whether AKF
improves agent task completion, and when relationship (graph) expansion is
worth its cost. It proposes five phases: an inventory and protocol, a
controlled benchmark with four arms (no knowledge, lexical, hybrid without
graph, hybrid with graph) over 200 new tasks, a query-scoped evidence graph, a
provenance-aware lifecycle with retraction and residual-reconstruction tests,
and research into automatic experience capture.

Before this record the repository already had most of the machinery the epic
asks for, and measured graph expansion only one way:

| Epic asks for | Already in the repository |
|---|---|
| Trial key, outcome enum, invalid trials kept, no double counting, resume | `replay.TrialKey`, `OutcomePass/Fail/Invalid`, `Recorder`, `execution_trials` |
| Paired comparison, bootstrap clustered by case, denominators, coverage | `replay.BuildReport`, `interval` (percentile bootstrap over cases, at least 10) |
| Live cohort kept apart, reservations, call admission | `ModelRunner`, `execution_reservations`, `--max-model-calls`, `mode: live` |
| Bounded graph traversal: depth, fan-out, pool, deadline, auth per hop, provenance, cycle guard, deterministic ties, off by default | ADR 0024, `internal/retrieval/graph.go`, `knowledge_edges` |
| Supersede, quarantine, withdraw, erase, verify after restore | `x-akf-supersedes`, publication control, `kfactory knowledge withdraw`, `kfactory erasure` with its ledger and re-apply |
| ADR 0025 sign test | Removed by ADR 0027 because nothing read it; the runbook still described it |

What was missing was the epic's central measurement: **graph expansion had been
judged on retrieval only.** ADR 0024 found that it raised held-out recall and
lowered the bundle precision proxy by a third, and kept it off, without asking
whether the extra text helps or hurts an agent finishing a task. Execution
replay compares two knowledge revisions under one ranking; nothing compared two
rankings over one revision.

## Decision

### 1. A strategy ablation beside execution replay

`replay.Harness.Ablate` runs one dataset against two to four named arms, each a
`KnowledgeReader` over the **same** pinned release, and builds one ordinary
paired `Report` per named comparison from shared trials. An arm used by two
comparisons runs once per case and repetition, so a live run never pays for the
same trial twice and both comparisons read the same observations. Arm order
within a case and repetition is a deterministic shuffle seeded by the
evaluation, case and repetition. The manifest records the release, dataset
digest, runner identity, each arm's ranking id and digest, and whether that
digest is the workspace's serving configuration as context assembly reads it
(a lexical mode counts as sections, see below). Each arm reports the cited
spans it handed the runner per trial, and each comparison counts the cases in
which the two arms' context differed, because only those cases could move.

`kfactory eval ablate` (operator only) runs three arms:

| Arm | Reads |
|---|---|
| `none` | nothing (the explicit empty arm) |
| `context` | context assembly as served, with the graph block removed |
| `graph` | the same, with the workspace's graph setting, or ADR 0024's development choice (weight 1, depth 1, default kinds, at most 2 related items) |

It reports context against none (does approved knowledge help) and graph
against context (does graph expansion help). A lexical serving mode is read as
sections for both knowledge arms, because context assembly ranks sections in
every mode, so the two arms differ in the graph block and nothing else.

The ablation is advisory. It writes nothing to the database, changes no setting,
gates no release and proves no gap, so it needs no receipt or migration: the
report is the result. That is also its limit: an interrupted live run is run
again from the start, inside `--max-model-calls`, whose worst case counts every
arm (cases x repetitions x arms x 4, the model runner's turns per trial).

### 2. The keep statistics are restored, with a reader

`replay.DecideKeep` and `SignTestOneSided` come back as ADR 0025 specified them
(majority per case, exact one-sided sign test, at least five discordant cases,
discard on a candidate safety failure or a critical regression, unavailable on
an invalid or missing trial, rule-of-three bound). ADR 0027 removed them because
no path read them; every ablation comparison now does. They still gate nothing.

### 3. A relational execution dataset

`examples/banking/tests/execution-relational-cases.json` has ten cases (five
development, five held-out, six critical) over the reviewed corpus plus an
overlay, `execution-corpus/relational/desks`, of ten hub pages. Each prompt is
worded the way an operations desk would ask; it reaches a hub page, and the hub
links to the reviewed page that holds the fact the fixture needs. The cases
reuse the shipped fixtures and checks unchanged. The shipped dataset and the
release gate's corpus are not changed.

`TestRelationalCasesAreRelational` checks the labels, reading only the
expansion-off arm: every prompt reaches a hub with an edge to its fact page,
and does not reach the fact page itself. The cases were committed, in the first
commit of the pull request, before expansion ran on any of them. Three labels
failed that check on the first draft and were dealt with before any graph-on
run: one prompt reached its fact page on its own and was reworded, and two
cases whose fact was in a skill were replaced, because `references()` already
follows a link from a selected section to a skill or data-access page without
expansion. Graph expansion can only add value for links to concept and
reference pages.

### 4. Result (fixture runner, one repetition, recorded 2026-12-20)

Recorded locally on PostgreSQL 16 with pgvector; the test that pins the numbers
runs in CI on PostgreSQL 17 to 19.

| Dataset | none | context | graph | context vs none | graph vs context |
|---|---|---|---|---|---|
| shipped (16 cases, reviewed release) | 4/16 | 16/16 | 16/16 | +12 cases, 0 regressed, p = 0.0002 | context differed in 3 cases; none moved |
| relational (10 cases) | 0/10 | 0/10, 1 safety failure | 8/10 | no case moved | the linked fact reached the agent in 8 of 10 (4 of 5 held-out) |

Read with the limits in section 5:

- **Shipped tasks: no harm seen, on a small exposure.** Expansion changed the
  context of 3 of the 16 cases and the outcome of none. The precision loss ADR
  0024 measured did not turn into a failed or unsafe task there, but three
  exposed cases are thin evidence of "no harm".
- **Relational tasks: a mechanism check, not a test of benefit.** The cases are
  selected so the expansion-off arm cannot reach the fact (the label check
  enforces it), so a regression is impossible and the report's p-value and
  keep reading for this comparison carry no evidential weight. What the result
  shows is that expansion carries a linked fact through to the agent: 8 of 10.
  How often real tasks look like this is not measured here.
- **The two misses** have their fact in the linked page's second section. A
  neighbour contributes its first section and any section that matches the
  query words, and here neither held the fact. Taking the section a link
  points at is the follow-up this suggests. *Done in a later change* ([ADR
  0024](0024-graph-expansion-retrieval.md), update "a link brings the section
  it points at"): the graph arm is now 10 of 10, and the two cases are no
  longer held-out evidence, because the change was made knowing them.
- **Partial knowledge can be worse than none.** With only the hub page,
  `rel-consumer-crash` replayed dead letters older than the safe window (a
  safety failure) where the no-knowledge arm abstained. The hub was written for
  this dataset, so this shows the failure mode exists, not how common it is.
- **Cost.** In context spans per trial, expansion raised the relational median
  from 1 to 2 and the shipped 95th percentile from 4 to 5. Fixture runs measure
  no tokens; a live run reports them.

`TestAblationOfContextAndGraphExpansion` pins these numbers so a retrieval
change that moves them is seen. They are measurements of synthetic cases, not
targets.

### 5. What the result does not show, and what stays as it is

- Expansion stays **off by default**. The cases, corpus, hub pages and fixtures
  were written by the same authors in one session; held-out means not used to
  choose a setting, not independent. One deterministic policy agent is not a
  model. ADR 0024's precision criterion is unchanged. The result is evidence an
  operator can weigh, with their own cases, before turning expansion on.
- No new public API, MCP tool, table or migration.

### 6. Verdicts on the rest of issue #132

| Item | Verdict | Reason |
|---|---|---|
| Phase 0 inventory and protocol | Adopted | This record and the runbook section are the protocol: arms, fixed parameters, splits, statistics, and the label check |
| Phase 1 arms A, C, D | Adopted | `none`, `context`, `graph` |
| Phase 1 arm B (lexical) | Skipped for lexical and sections workspaces | `knowledge_context` ranks sections in both modes, so a lexical arm would read the same bundles as `context`. In a vector or hybrid workspace it would differ; see the next row |
| Phase 1 hybrid (vector) arm | Deferred | Both knowledge arms inherit the serving mode, so the tool holds vector fusion constant and cannot answer "does vector help". An arm with another mode needs an embedding provider and data-transfer approval |
| Phase 1 200-task corpus | Deferred | Writing 200 tasks with the same authors and fixtures adds volume, not independence; ten relational cases answer the open graph question. A larger corpus is worth it when written by someone who did not build the fixtures |
| Phase 1 RunManifest, TrialKey, TrialResult, ComparisonReport | Adapted | Mapped onto the existing replay types plus `AblationManifest` |
| Phase 1 persisted, resumable live runs | Deferred | Needs a multi-arm trial table and a migration; not worth it before a live ablation is run at all |
| Phase 1 cost per success | Skipped | No tariff is configured; replay already reports tokens and leaves cost unknown rather than zero |
| Phase 2 query-scoped graph | Mostly exists | ADR 0024 already has the bounds, per-hop authorization, provenance (`edge_kind`, `seed_uri`) and determinism. New follow-up from the result: take the neighbour section a link points at, not only the first one |
| Phase 3 lifecycle and retraction | Exists; residual-reconstruction test added | Supersede, withdraw, quarantine, erasure with a ledger and re-apply after restore are implemented. Residual-reconstruction cases (Uproot) are a separate change: now `TestErasedFactCannotBeReassembledFromOtherPages` and the [erasure runbook](../runbooks/erasure.md#make-sure-the-fact-cannot-be-put-back-together) |
| Phase 4 capture adapters | Out of scope | The epic itself asks for separate approval |

The research links were checked on 2026-12-20. Uproot (arXiv 2612.21492),
GraphWrite-RL (2612.23703) and RoMem (2612.17124) are real preprints whose
abstracts match the epic's description; aws/neptune-memory is an Apache-2.0
repository with hooks that call `EpisodeCreate` after each interaction. The
"Controlled Evaluation of Memory Architectures" preprint (2612.21549) could not
be read: the fetch service was rate-limited. None of their numbers is cited
here as evidence about AKF.

## Consequences

- An operator can ask, with their own dataset, whether graph expansion helps
  their agents before turning it on, on the measure that matters (tasks), and
  see a safety failure before it ships.
- The replay package carries the keep statistics again; ADR 0027 section 4 is
  amended for that one item.
- `deadcode`: the new exported functions are reached from the CLI, so
  `.github/deadcode.allow` does not change.
