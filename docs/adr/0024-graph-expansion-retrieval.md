# ADR 0024: Graph expansion over the approved release (GraphRAG-style context)

**Status:** Accepted (implemented; expansion stays off by default, see the Updates)
**Date:** 2026-12-08
**Amends:** [ADR 0002](0002-knowledge-storage.md) (the "no graph database" decision is kept, and a derived edge table is added beside the index) and [ADR 0006](0006-retrieval-sections-and-vector.md) (context assembly gains a bounded, gated expansion step)

## Context

Agents use `knowledge_context` and `POST /v1/context` for context engineering:
a bounded, cited bundle of whole sections from the active release
(`internal/retrieval/context.go`). Ranking finds sections that match the query
text. It does not find knowledge that is *related* to a match but shares few of
its words. Examples from the banking fixture:

- A concept about movement-event deduplication matches "dedup key". The Avro
  contract that defines `eventId`, and the data-access page for the movements
  topic, use different words and do not rank.
- A procedure (Agent Skill) for a test names a service. The concept page with
  that service's invariants is not linked from the selected section, so it is
  not followed.

The usual GraphRAG answer is to extract entities and relationships, store them
as a graph, and expand retrieval along it, sometimes with community summaries
written by a model. Several of those pieces conflict with the hard rules in
`AGENTS.md` and with earlier ADRs:

- Git is the source of truth for approved knowledge (ADR 0002). A graph that a
  model infers, and that a reviewer never saw, would be unreviewed knowledge.
- Visibility is decided before ranking by one SQL fragment
  (`internal/index/servable.go`, ADR 0006 decision 3, ADR 0023). An expansion
  that reads a neighbour without that fragment would let withdrawn,
  quarantined, revoked or out-of-window items back into a bundle.
- Context assembly calls no model and has no cache (ADR 0006 decision 4).
- A ranking change is adopted only after a held-out gain on the benchmark, and
  the ranking configuration's digest is bound into every release-gate receipt
  (ADR 0006 decision 6, ADR 0011 decision 3).
- Under forced row-level security, PostgreSQL does not use GIN indexes for the
  full-text and trigram operators on the app role (ADR 0018 decision 4). Any
  new read has to stay bounded without them.

### What the repository already has

The data already has graph shape. Retrieval does not traverse it:

| Structure | Where | Used today for |
|---|---|---|
| Markdown links between items | `okf.Item.Links` (`internal/knowledge/okf/okf.go`), `linkPattern` and `references()` in `context.go` | One hop at query time, only to `skill` and `data-access` targets, at most `maxReferences = 8`, parsed from the selected section text by regex on every request |
| Typed claims (entity, predicate, value, scope) | `knowledge_claims` (migration 007), `internal/knowledge/claims` | Conflict detection (`internal/governance/scan.go`). Written after promotion, keyed by `release_id`, so a private candidate has none |
| Item → source provenance | `knowledge_source_links` (migration 005) | Revocation, drift and the visibility check |
| Item → successor | `knowledge_items.superseded_by` | Filtering only |
| Data-access contract → source | `data_access.source_ref` in item metadata | Revocation |
| Run → item | `experience_knowledge_links` (migration 006) | Learning signals. These rows are agent observations, not approved knowledge |

Two constraints follow from how the index works:

1. Index rows hang off `knowledge_items`, which is keyed by `(workspace_id, uri,
   git_sha)`. `insertDocs` (`internal/index/index.go`) writes items, the search
   row and sections in one transaction, for a published SHA or a
   `candidate:<id>` revision. Anything keyed the same way follows staging,
   promotion, rollback and pruning without new code.
2. `knowledge_claims` is release-scoped and written by a later governance scan.
   The release gate's `EvaluationSource` reads a private candidate that has no
   release row yet, so claims as they are stored today cannot be used to rank a
   candidate and its baseline the same way.

## Decision

Add **graph expansion** as a deterministic, bounded, opt-in step of context
assembly. It walks a derived edge table that the index writes from the
approved Git tree. No graph database, no model and no new process are added.
Default retrieval is unchanged until a held-out benchmark shows a gain.

### 1. Edges are derived at index time from the tree, and hang off items

Add `knowledge_edges` to `migrations/003_knowledge_index.sql` while the
baseline is still editable (before `v0.1.0`), or as `009_knowledge_edges.sql`
after it:

```sql
CREATE TABLE knowledge_edges (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    knowledge_item_id uuid NOT NULL,           -- the source item (one revision)
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 9999),
    kind text NOT NULL CHECK (kind IN ('links-to', 'shares-entity', 'implements', 'reads', 'supersedes')),
    target_uri text NOT NULL CHECK (length(target_uri) BETWEEN 1 AND 1000),
    -- The section of the source item the edge was found in, or '' when the
    -- edge comes from frontmatter or a contract. Lets a citation point at it.
    section_id text NOT NULL DEFAULT '' CHECK (section_id = '' OR section_id ~ '^s[0-9]{1,4}-[a-f0-9]{12}$'),
    -- For shares-entity: a digest of (domain, entity). Never the text.
    key_digest text NOT NULL DEFAULT '' CHECK (key_digest ~ '^[a-f0-9]{0,64}$'),
    PRIMARY KEY (workspace_id, knowledge_item_id, ordinal),
    FOREIGN KEY (workspace_id, knowledge_item_id)
        REFERENCES knowledge_items (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX knowledge_edges_target ON knowledge_edges (workspace_id, target_uri);
CREATE INDEX knowledge_edges_key ON knowledge_edges (workspace_id, key_digest) WHERE key_digest <> '';
```

- Edges are keyed by the source item's row, so they belong to exactly one
  revision, like `knowledge_sections`. A private candidate gets its own edges
  when `StageCandidate` runs `insertDocs`, and the release gate can rank
  candidate and baseline with the same code. Pruning a release cascades.
- The target is a **URI, not a row id**. Whether the target is served is
  decided at read time by the visibility fragment (decision 3), never at write
  time.
- It is a forced-RLS tenant table: add it to `008_row_level_security.sql` (or
  the new migration) and grant `SELECT, INSERT, DELETE` to `akf_app` in
  `GrantAppRole` (`internal/storage/postgres/db.go`). `internal/sources/acl_test.go`
  already fails when a tenant table is missing from RLS.
- Each item writes at most `MaxEdgesPerItem = 64` edges. Extra edges are
  dropped in a stable order and counted in an index warning, so one large page
  cannot grow the table without bound.

### 2. Edge kinds and where each comes from

Every edge is a pure function of the Git tree and the workspace's lifecycle
policy at index time. A pure package `internal/knowledge/graph` computes them
from the documents `loadDocs` already builds, so `kfactory validate` and the
index agree.

| Kind | Source | Rule |
|---|---|---|
| `links-to` | `okf.Link` with `Kind == "bundle"`, and links inside `SKILL.md` | Resolved to an item URI the same way `resolveLink` does today. A link to a path that is not an item writes no edge. URL and external links write no edge |
| `implements` | A skill's links to concepts, and a concept's links to skills | `links-to` that crosses concept → skill or skill → concept. Kept separate so the policy can weigh "how to do it" apart from "what is true" |
| `reads` | A data-access contract's `source_ref` and a concept's link to a data-access page | Links a concept or skill to the contract an agent needs to read current data |
| `supersedes` | `superseded_by` frontmatter | Written as metadata only. Expansion never follows it to an older item. It only lets a bundle say "replaces X" |
| `shares-entity` | Deterministic claims from `claims.Extract` with origin `contract`, `pattern` or `declared` | Two items of the same revision with the same `(domain, entity)` group. Stored as one edge per item with `key_digest`, so the join is `key_digest = key_digest` and the number of rows is linear, not quadratic |

Claims with origin `model` never create an edge. A model proposal is a lead
without authority (the `knowledge_claims` check already says this), and an edge
would turn it into retrieval behaviour.

`claims.Extract` is pure and already runs in governance. Calling it at index
time only adds the `(domain, entity)` digest per item. It does not write
`knowledge_claims` or change the governance scan.

### 3. Expansion reads neighbours through the same visibility statement

Add a section-pool mode `"neighbours"` to `index.SectionQuery`, beside
`match`, `refs`, `caveats` and `all`:

1. The read runs inside the same `REPEATABLE READ` transaction and read scope as
   the ranked pool (`postgres.WithWorkspaceRead`, ADR 0018). It uses the same
   `release_session_id` and returns `ErrRevisionChanged` on a moved release,
   like `references()` and the caveat reader.
2. Seeds are the items of the sections the assembler took with reason `match`.
3. One statement takes the edges of the seeds and, for `shares-entity`, the
   other items of the same revision that carry the same `key_digest`. It then
   joins the target URIs back to `knowledge_items` of the **same** revision and
   applies `itemServedSQL`, `releaseServableSQL`, approval, stability and
   supersession, before any row leaves the database. An edge to a withdrawn,
   revoked, out-of-scope, expired or quarantined item returns nothing.
4. Depth is **one hop** in the first version. A second hop is a recursive CTE
   with `depth <= 2` and a row limit. It needs its own benchmark result before
   it is enabled, because the number of rows grows quickly with each hop. The
   CTE carries a cycle guard (the path of URIs visited, and a step to a URI
   already on the path is not taken), so `a → b → a` adds nothing. The read
   runs under a transaction-local `statement_timeout`, so a fan-out that the
   row limit does not catch fails that one context call instead of holding the
   snapshot.
5. The read returns at most `NeighbourPool = 50` sections: the first section of
   each neighbour, plus sections that match the query text in that neighbour,
   scored with the same `lexicalScore`. (Superseded: see the update "a link
   brings the section it points at" below.)

### 4. Assembly: neighbours compete for the budget, they never replace matches

In `Engine.Context`, after the `match` loop and before `references()`:

- A neighbour enters with a new reason, `ReasonRelated = "related"`, and with
  the edge kind and the seed URI in its citation. An agent can then tell "this
  matched" apart from "this is linked from what matched".
- Neighbour score is
  `graph_weight × edge_weight[kind] × seed_score + lexical_score(neighbour)`. It
  is rounded with `round6`, and ties break by URI and ordinal, as today.
- Neighbours share `maxContextSections`, the token budget and `maxPerItem` with
  matches. They are considered **after** every match candidate, so expansion can
  only fill budget that matches left. A bundle with expansion on can be no
  worse on the match-only metrics.
- Caveats come with a neighbour through the existing `considerWithCaveats`
  path. A neighbour whose caveats are incomplete is left out with the existing
  warning.
- `references()` stays as it is for compatibility. With expansion on, a link
  that the edge table already covers is not read twice: the `seen` map already
  removes duplicates by `(uri, section)`.
- `knowledge_search` does not change. Expansion is a context-assembly feature.
  Search results stay a ranked list of matches.

### 5. Configuration and the ranking identity

Extend `retrieval.Config` (`internal/retrieval/config.go`):

```go
// Graph is off at its zero value and then left out of Config.Digest.
Graph GraphConfig `json:"graph,omitempty"`

type GraphConfig struct {
    Weight     float64            `json:"weight,omitempty"`      // 0..10, 0 = off
    Depth      int                `json:"depth,omitempty"`       // 1 (2 needs its own result)
    Kinds      map[string]float64 `json:"kinds,omitempty"`       // per-kind weight, 0..1
    MaxRelated int                `json:"max_related,omitempty"` // <= maxContextSections
}
```

- At zero the field is left out of `Config.Digest`, like the freshness and
  authority weights (ADR 0018 decision 7), so existing receipts and default
  rankings do not change.
- When it is set, it joins the digest and therefore the evaluator digest of
  every release-gate receipt, so a receipt bound to a ranking without
  expansion is not reused for one with it. `RankingVersion` is **not** bumped:
  `Config.Digest` hashes it with the configuration, so a bump would change
  the digest of every workspace, including those with expansion off. The
  `omitempty` graph block is what tells the two rankings apart.
- The environment variables are `SEARCH_GRAPH_WEIGHT`, `SEARCH_GRAPH_DEPTH` and
  `SEARCH_GRAPH_KINDS`. `Validate` refuses NaN, values out of range and unknown
  kinds, as it does for the other weights.
- Expansion works in `sections`, `vector` and `hybrid-rrf` modes. In `lexical`
  mode (whole items) it is refused at startup, because there is no section to
  expand from.

### 6. Adoption is gated by the benchmark

Expansion is shipped **off**. An operator turns it on for a workspace only
after:

1. The retrieval benchmark (`examples/banking/tests/retrieval-cases.json`, run
   by `Test34DBenchmarkReport`) gains labelled **relational** cases. In these,
   the correct page shares few words with the query and is reachable by an
   edge. Their held-out split must be written before tuning.
2. On the held-out split, with expansion on against off: critical recall@k and
   MRR do not fall, at least one of them rises strictly, forbidden exposure stays
   zero, and the no-answer false positive rate does not rise. This is the ADR 0006
   decision 6 rule plus the strict-gain rule of ADR 0011 decision 3.
3. The bundle precision proxy does not fall. This is the share of bundle
   sections that are labelled relevant. Expansion adds text, and adding text
   that is not relevant is the main way context engineering gets worse.
4. Context latency at p50 and p95 on 15,000 sections (the ADR 0018 measurement)
   is reported. Expansion adds one statement per context call.

The same benchmark runs as part of candidate evaluation, so a knowledge change
that breaks an edge-dependent case is caught at the release gate like any other
regression.

### 7. What is explicitly not decided here

- **No graph database or extension.** No Neo4j or Apache AGE. Both were
  evaluated on their merits, not only excluded by ADR 0002 (see Alternatives
  considered). The deciding facts are relational: visibility
  (`itemServedSQL`, `releaseServableSQL`) must be applied in the same
  `REPEATABLE READ` snapshot as the ranked pool and with the same
  `release_session_id` (ADR 0018); edges keyed by the item row cascade through
  staging, promotion, rollback and pruning like `knowledge_sections`; the app
  role is `NOSUPERUSER NOBYPASSRLS`; CI and Compose pin the
  `pgvector/pgvector:pg19` image; and the Helm chart takes an external
  database URL. A recursive CTE over one indexed table is enough for one or
  two hops on a release of thousands of items. If a graph store is ever
  forced, Apache AGE is the preferred fallback, because it stays in the same
  database and the same transaction. Neo4j is ruled out because it cannot share
  the snapshot. Revisit this decision only on one of these triggers: a depth
  greater than 2 that shows a benchmark gain, a need for graph analytics
  (communities, centrality, paths), millions of edges per release, or
  traversal across releases. The first step on a trigger is PostgreSQL's own
  SQL/PGQ (`GRAPH_TABLE`) over the same tables, before any extension.
  Anything else needs its own ADR, and it would have to meet the same RLS,
  snapshot and visibility rules.
- **No model-written community summaries.** Summaries of clusters would be
  model text that no reviewer approved. If they are wanted later, the curator
  can propose them as ordinary OKF concepts through the normal evidence, PR and
  human-merge path. They would then be approved knowledge like any other page.
- **No graph from experience or feedback.** `experience_knowledge_links` and
  feedback are hypotheses. They can propose an edge (a missing link) to the
  curator through the existing gap path. They never write `knowledge_edges`.
- **No new MCP tool for graph traversal.** If agents need to browse the graph
  (for example `knowledge.neighbours`), that is a separate change. It must carry
  `untrusted_content` and `Notice` on both transports and in `sdk/go/akf`, use
  `retrieval.Public` only, and come with its own security review.

## Consequences

### Positive

- `knowledge_context` can return the contract, skill or data-access page that a
  matched concept depends on, even when it shares no words with the query. This
  is the core benefit of GraphRAG, without an unreviewed graph.
- Every edge can be traced to a line in Git (a link, a frontmatter field or a
  deterministic claim span). A reviewer who changes a link in a PR changes the
  graph, and the release gate measures the effect.
- Candidate and baseline are expanded by the same code over their own edges, so
  receipts stay comparable.
- The per-request regex parse of section text in `references()` can later be
  replaced by an indexed lookup.

### Negative and risks

- **Index cost.** One more insert batch per item (at most 64 rows) in
  `insertDocs`, inside the staging transaction. Staging time goes up by the
  same proportion. Staging locks only the candidate (ADR 0018 decision 2), so
  searches do not wait for it.
- **Read cost.** One more statement per context call while expansion is on.
  `shares-entity` joins on `key_digest`. A very common entity (for example a
  domain-wide "customer") can fan out. The per-query pool bound limits the
  rows, but such a key should be excluded by a stop-list in the lifecycle
  policy, and the benchmark should include it.
- **Budget pressure.** Related sections take budget that further matches could
  have used. Decision 4 orders them after all matches. The precision proxy in
  decision 6 is what shows whether the trade is worth it.
- **Prompt-injection surface.** A neighbour is text that the query did not ask
  for. It is still approved, release-pinned and marked untrusted, like any
  fragment. Expansion does not change the trust of what is returned. It does
  widen what can be returned for a given query, so the adversarial scenario in
  `make demo-v2` should include a page that is reachable only by an edge.
- **Schema change.** Before `v0.1.0` the table goes into the baseline, and
  anyone running from `main` must recreate their database. After `v0.1.0` it is
  an additive migration, and the next publication fills it. Until then, an
  active release has no edges, and expansion adds nothing, with a
  `graph-index-incomplete` warning, the way the vector path reports
  `vector-index-incomplete`.

### Neutral

- `deadcode`: new exported helpers that only tests reach go into
  `.github/deadcode.allow` in the same change.
- Docs to update with the implementation: `docs/runbooks/retrieval.md`
  (configuration and benchmark), `docs/architecture.md` (retrieval and context
  assembly), `docs/codebase-map.md` (`internal/knowledge/graph`),
  `docs/security.md` (retrieval and context), `schemas/openapi.yaml` (the
  `related` reason and the citation fields of `POST /v1/context`), and the MCP
  tool description of `knowledge_context`.
- No new process and no new external edge, so the architecture diagram source
  does not need to be regenerated.

## Implementation plan

Each step is one pull request and leaves `make check` green:

1. `internal/knowledge/graph`: pure edge derivation from `okf.Bundle`, skills,
   contracts and `claims.Extract`. Table tests on the banking fixture,
   including links outside the bundle, broken links, the per-item cap and
   `model`-origin claims, which must produce no edge.
2. Schema, RLS, grant and `insertDocs` writing edges. Tests show edges follow
   staging, promotion, rollback and pruning, and RLS isolation between
   workspaces.
3. The `neighbours` section-pool mode in `internal/index/sections.go`. Tests show
   that every reason an item is not served also hides it as a neighbour:
   withdrawal, revocation, tags, quarantine, lifecycle window, data-access
   expiry, scope and another workspace. Snapshot tests show a release move
   during the read gives `revision_changed`.
4. `GraphConfig`, digest and assembler changes. Tests
   show that at zero weight bundles and `Config.Digest` are byte-identical to
   today on `retrieval-cases.json`.
5. Relational benchmark cases, the held-out report and the precision proxy. Then
   one of two outcomes: record the result and leave expansion off, or record the
   gain and document the operator setting. The outcome is written as an
   `Update` section of this ADR.

## Update (2026-12-08): implemented, and expansion stays off

All five steps of the implementation plan are in the code. The edge table is in
`migrations/003_knowledge_index.sql` and its row-level security in
`migrations/008`.

**Benchmark result (decision 6).** `retrieval-cases.json` gained ten relational
cases, five dev and five held-out. The held-out cases were written and committed
with the dev ones, before expansion was run on any of them. The setting compared
with expansion off was chosen on the dev split only: weight 1, depth 1, default
kinds and `SEARCH_GRAPH_MAX_RELATED=2`. On dev every weight from 0.25 to 2 gave
the same result, because a neighbour only fills budget the matches left. Of the
settings with the highest dev recall, `MaxRelated` 2 lost the least bundle
precision. Results are from `knowledge_context`, k = 5, PostgreSQL 16 in a
4-core container:

| Held-out (20 answerable + 4 no-answer) | Off | On |
|---|---|---|
| Recall@5 | 0.812 | 0.887 |
| Critical recall@5 | 0.750 | 0.861 |
| MRR | 0.900 | 0.900 |
| Forbidden exposures | 0 | 0 |
| No-answer false positives | 0 of 4 | 0 of 4 |
| Bundle precision proxy | 0.760 | 0.501 |
| Context latency p50 / p95 (benchmark corpus) | 5.8 / 8.6 ms | 9.5 / 13.8 ms |

On dev: recall 0.881 to 0.952, critical recall 0.700 to 0.800, MRR 0.929 to
0.929, precision proxy 0.747 to 0.568. No dev setting kept the precision
proxy: the best was 0.580, with `MaxRelated` 1, which also lost half the recall
gain.

Criterion 2 holds: critical recall rises strictly, MRR does not fall, forbidden
exposure stays zero and no-answer false positives do not rise. Criterion 3
fails: the precision proxy falls by about a third, because a neighbour is added
to most bundles, not only to those of relational queries. Two of the five
held-out relational cases gain nothing, because no page matched their query, so
there was no seed. **Expansion therefore stays off by default.** No operator
setting is recommended. A workspace may turn it on only after the same
comparison, on its own labelled cases, passes all four criteria.

**Latency (criterion 4).** `TestGraphExpansionLatencyAtScale` (opt-in,
`AKF_GRAPH_SCALE=1`) indexes 3,000 generated items with 15,000 sections and
9,000 edges. In the same container, where each section-pool statement already
took about 2 s:

- A narrow query took 4.4 s p50 (6.2 s p95) with expansion off and 8.6 s p50
  (9.9 s p95) with it on. Depth 2 took 9.8 s p50 (10.2 s p95).
- A broad query, whose matches fill the eight sections, makes no neighbour read.

The first version of the neighbour statement was planned as a scan of every
item of the revision per edge on a freshly indexed release, and hit its 5 s
`statement_timeout`. The walk now fixes the join order with `LATERAL`
subqueries. These numbers come from a shared container, not from the ADR 0018
host, and say how expansion compares with off, not what production latency is.

**Deviations from the text above.**

- A data-access `source_ref` names a registry source, not an item, so it makes
  no `reads` edge. `reads` comes from links to a contract. The contract and
  concept relation is covered by `shares-entity` on the contract's entity.
- A `shares-entity` edge is stored only for a key that at least two items of
  the release hold. Its `target_uri` is the item itself, and the read joins on
  `key_digest`. The stop-list (`lifecycle.graph_stop_entities`) matches entity
  names only, and it is part of the lifecycle policy version.
- Dropped edges past `MaxEdgesPerItem` are logged as a warning at index time.
  They are not an item warning.
- `SEARCH_GRAPH_MAX_RELATED` is an extra variable (0 to 8). The `Graph` field
  uses `omitzero`, so the zero block stays out of `Config.Digest`.
  `TestGraphOffIsByteIdentical` pins the digests and every bundle of the
  dataset against goldens produced by the engine before step 4.
- `edge_kind` in a citation is the kind of the last hop. `references()` does
  not repeat an item already taken as `related`.
- `graph-index-incomplete` fires when the release has no edges at all. A
  neighbour read is skipped when the matches already fill the section limit.
- Depth 2 is implemented behind `SEARCH_GRAPH_DEPTH=2`. Every intermediate item
  must itself be served. It has no benchmark result of its own and is not
  recommended.

## Update (2026-12-20): measured on task outcomes

[ADR 0029](0029-strategy-ablation-on-task-outcomes.md) ran the execution replay
cases against context assembly with expansion off and on, over the same
release, with the setting above (weight 1, depth 1, default kinds,
`MaxRelated` 2) and the deterministic fixture runner. On the 16 shipped cases
expansion changed the context of 3 and the outcome of none, so the precision
loss above did not turn into a failed or unsafe task there, on a small
exposure. Ten new relational cases, selected so the fact is reachable only
through a link from the page the prompt reaches, check the mechanism: the
linked fact reached the agent in 8 of 10. That shows expansion can carry a fact
through, not how much it helps on real tasks. The two misses have the fact in
the linked page's second section, which a neighbour does not contribute unless
it matches the query words: a candidate refinement, not a change made here.

Expansion stays off by default. The cases were written with the fixtures, and
criterion 3 above is unchanged. An operator can now run the same comparison on
their own cases with `kfactory eval ablate` before turning it on.

## Update (2026-12-20): a link brings the section it points at

The refinement suggested above is made. What a neighbour contributes now
depends on the last hop of the path that reached it, not only on the query:

| Last hop | Sections of the neighbour read |
|---|---|
| A link with a fragment (`page.md#backoff`) that names a heading of the target | That heading's section |
| A link with no fragment, or one that names no heading | The target's first `PageSections` sections: 2 by default (`index.NeighbourPageSections`), because the link names the page, not its first section. 2 is the assembler's per-item bound, so a linked page brings what any item can and no more. `SEARCH_GRAPH_PAGE_SECTIONS=1` keeps the first version's single section |
| `shares-entity` | The first section, as before: two items making a claim about one entity is a looser relation than a link a reviewer wrote |

In every case a section that matches the query is also read, as before. An item
reached by several paths gets the union. In the bundle, the section a fragment
points at is that neighbour's first, ahead of a better-scored section of the
same page, and its citation names the path that pointed at it. `MaxRelated`,
`maxPerItem`, the section limit and the token budget are unchanged, and
neighbours still come after every match. When the 50-row read is full, every
neighbour's head rows (its first section and any section a fragment names)
are kept before any page's further sections.

- **Where the fragment is resolved.** At index time, by
  `sections.Anchor` against the target's body in the same tree, and stored as
  `knowledge_edges.target_section_id` in the baseline schema, which is still
  editable before `v0.1.0`: a database created from `main` before this change
  must be recreated. A heading's anchor is its GitHub-style slug
  (`sections.Slug`), with `-1`, `-2` for repeated headings, compared without
  regard to case after percent-decoding. Inline Markdown in a heading is not
  rendered first, so a heading with a link or emphasis may not resolve. A
  fragment that does not resolve stores nothing, is logged as an index
  warning, and the link reads as a link to the page. Two links to different
  headings of one page are two edges, up to `MaxFragmentsPerTarget = 2` per
  page, because a bundle takes at most two sections of an item and a table of
  contents would otherwise spend the item's 64 edges on one page.
- **Visibility is unchanged.** The section filter runs inside the same
  visibility statement as before. An item that is not served is not a
  neighbour, whatever section a link names (`TestNeighboursHideWhatEveryReadHides`
  now includes a fragment link).
- **Ranking identity.** `Config.Digest` gains `graph_version` (`graph-v2`) when
  expansion is on, so a receipt bound to the first version of expansion is not
  reused for this one, and `page_sections` joins it when set. The default of
  `PageSections` is not in the digest, so changing it needs a new
  `GraphVersion` (`TestGraphVersionPinsTheDefaults`). With expansion off the
  digest and every bundle are unchanged (`TestGraphOffIsByteIdentical`).
  `RankingVersion` is not bumped.

**Result, PostgreSQL 16, same machine, before and after the change**, with the
setting used above (weight 1, depth 1, default kinds, `MaxRelated` 2, default
`PageSections`).

| Measure | Before | After |
|---|---|---|
| Relational execution cases, graph arm (mechanism check) | 8 of 10 (4 of 5 held-out) | 10 of 10 (5 of 5 held-out) |
| Shipped execution cases, graph arm | 16 of 16, context differed in 3, none moved | 16 of 16, context differed in 3, none moved |
| Retrieval benchmark held-out, expansion on: recall@5 / critical recall@5 / MRR | 0.887 / 0.861 / 0.900 | 0.887 / 0.861 / 0.900 |
| Retrieval benchmark held-out, expansion on: bundle precision proxy (off: 0.760) | 0.501 | 0.479 |
| Retrieval benchmark dev, expansion on: bundle precision proxy (off: 0.747) | 0.568 | 0.549 |

Read with care:

- **No fixture link has a fragment.** Every number that moved, the two
  relational cases and the precision proxy, moved because a link without a
  fragment now brings two sections of its page. The fragment path is covered
  by unit and integration tests only, and has no evaluation result.
- **The two relational cases that moved are the two misses** named above. The
  default of two sections was chosen knowing that both facts were in a second
  section, so the cases are no longer held-out evidence for it, and the
  relational cases cannot regress by construction (ADR 0029). A fact in a
  third section would still be missed.
- **The cost is precision.** The retrieval benchmark labels relevance per
  item, so a second section of a relevant page adds no recall, and a second
  section of an unrelated page lowers the precision proxy: about two points of
  a measure expansion already fails. `SEARCH_GRAPH_PAGE_SECTIONS=1` lets an
  operator measure the trade on their own cases with `kfactory eval ablate`.
- **Latency.** `TestGraphExpansionLatencyAtScale` (15,000 sections, 9,000
  edges) on this change, alone on a shared 4-core container with PostgreSQL
  16: a narrow query took 5.3 s p50 (6.0 s p95) off, 8.9 s p50 (9.8 s p95)
  with expansion on and 9.5 s p50 (10.7 s p95) at depth 2, inside the 5 s
  statement timeout of the neighbour read. That is in line with the first
  version's 4.4 / 8.6 / 9.8 s p50, measured in another container, so the
  two are not a clean before and after.

**Expansion stays off by default**, and criterion 3 is still not met.

## Update (2026-12-22): what counts as a link, and which one comes first

A correctness review of the graph found cases where a bundle held the wrong
page, missed the right one, or hid that an item was disputed. Each was
reproduced with a failing test first. `GraphVersion` is `graph-v3`.

**What an agent reads with expansion on or off:**

- **An open conflict is reported however the item entered the bundle.** Only
  matches were checked, so a linked skill, data-access page or neighbour in an
  open claim conflict was served with status `ok`. It now sets `conflicting`
  and `open-conflict:<uri>` like a match.
- **A followed skill or data-access link** brings the section its fragment
  names instead of the opening section, is taken in document order instead of
  alphabetical order when a page has more than eight, and is not followed when
  it is only shown in code. A reference link works although its definition is
  in another section, which costs one read for a bundle that has one. An item
  brings one section: the first a link names.
- **The conflict scan no longer fails on a release with a data-access
  contract.** A contract claim quotes no text, and its missing spans were
  written as `NULL`, which the column refuses. The whole scan failed, so such
  a workspace recorded no conflict at all.

**What makes an edge.** `sections.Links` is the one reading of links that
edges, bundle links and context assembly share: inline and reference links,
wrapped or nested text, `<target>`, any title quoting and percent-encoded
paths. A link in code (fenced, indented or a span) or an HTML comment, or with
an escaped bracket, is text. The scanner is not a full Markdown parser: links
in raw HTML and bare URLs are not read. The path check of an Agent Skill reads
the new forms and still reads links inside code, so it is stricter: a skill
that escapes its directory through a reference link is now refused.

- A link to a page with `superseded_by` leads to the page that replaced it,
  along a chain if there is one. It used to lead nowhere, because a replaced
  page is not served.
- A heading's anchor is taken from its rendered text, so a heading with a link
  or emphasis resolves. This replaces the limit stated in the update above.
- `MaxFragmentsPerTarget` counts per section that holds the links, not per
  page. A contents list no longer uses up the heading a later section names.
  A repeat of a link in another section is kept, after all other edges, so it
  is the first thing the 64-edge limit drops.

**Which neighbour comes first.** Related pages are ordered by how closely they
are tied to what the agent reads, not by name: first by hops, then a link in a
section the bundle holds (or a shared entity, which belongs to the whole item)
before a link in a section it does not, then by the score as before. The first
two are an order and not factors of the score, so a page two links away that
repeats the query words does not displace the page the text points at. A match
is still never displaced.

A section that another match links to by heading is now also brought when its
page already matched and has fewer than two sections in the bundle. It does
not count against `MaxRelated`, which bounds pages.

**Ranking identity.** `GraphVersion` covers the edges and their order.
`RankingVersion` is `kf34-sections-v3`, because the first list above changes
what a bundle holds with expansion off, and a receipt earned with the old
assembly must not vouch for the new one. No bundle of the benchmark differs in
anything but that string.

**Evidence.** The retrieval benchmark gives the same quality figures before
and after, with expansion on and off, and so do the shipped and relational
execution cases. None of them has the shapes above, which is why they did not
find these defects. Two new sets do:

| Check | Before | After |
|---|---|---|
| Edges of the graph bundle that match the labels (`graph-cases.json`) | 14 of 19, 5 wrong | 19 of 19, none wrong |
| Context cases of the graph bundle | 3 of 13 | 13 of 13 |
| Graph execution cases, graph arm (`execution-graph-cases.json`) | 0 of 5 | 5 of 5 |

The "before" figures have the scan fix applied, because without it the graph
bundle cannot be scanned. Both sets were written with the fixes and to show
these defects, so they are regression checks. They say nothing about how often
real pages have these shapes, or how much expansion helps.

**Expansion stays off by default**, and criterion 3 is still not met: bundle
precision on held-out stays at 0.479 with expansion on against 0.760 off.

## Alternatives considered

| Alternative | Why not |
|---|---|
| A graph database (Neo4j) next to PostgreSQL | It cannot share the `REPEATABLE READ` transaction of the ranked pool or its `release_session_id`, so a neighbour could come from a different release than the matches, or from one that a revocation or quarantine already closed. It also needs a dual write that must follow staging, promotion, rollback, revocation and pruning exactly like the index (duplicating the one visibility statement ADR 0023 consolidated), a new network edge and a new secret, and it adds a Cypher injection surface. ADR 0002 already decided against it |
| Apache AGE (a graph extension in PostgreSQL) | It is not in the pinned `pgvector/pgvector:pg19` image and is not offered by every managed PostgreSQL. For a non-superuser role it needs `LOAD` or a preload setting and `ag_catalog` on the search path. Its label tables have no foreign key or cascade to `knowledge_items`, so edges would not follow staging, promotion and pruning by themselves, and row-level security on those tables is unproven. One or two hops do not need it. It stays the preferred fallback if a graph store is ever forced, because it keeps the read in the same database and transaction (see decision 7) |
| LLM entity and relationship extraction (classic GraphRAG) | The resulting graph is model output that no reviewer approved, and it adds a model call at index time. It conflicts with "context is assembled, not generated" and with how claim authority works |
| Use `knowledge_claims` directly at query time | It is release-scoped and written after promotion, so a private candidate has none, and candidate and baseline could not be ranked the same way |
| Only widen `references()` to all item types | It is the cheapest change, but it stays one hop over links in the selected text and cannot express shared entities. It is still a fallback if decision 6 shows no gain for `shares-entity` |
| Make vector search (`hybrid-rrf`) the default instead | It addresses wording mismatch, not structural relations. The two are complementary, and the vector path has its own unmet adoption gate (ADR 0011) |
