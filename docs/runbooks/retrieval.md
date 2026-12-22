# Retrieval and context assembly

This runbook covers ranking modes, the section index, `knowledge_context`, release sessions, the benchmark and the optional vector path. The security properties are in [Security](../security.md#retrieval-and-context). The decision records are [ADR 0006](../adr/0006-retrieval-sections-and-vector.md) and [ADR 0018](../adr/0018-snapshot-reads-and-stored-match-vectors.md) (snapshot reads, stored match vectors, text-search configuration).

## What is served

One engine, `internal/retrieval`, ranks and assembles. It reads through a `Source`:

| Source | Built by | Can read |
|---|---|---|
| `retrieval.PublishedSource` (held by `retrieval.Public`) | factoryd, the MCP stdio server | the active release of the caller's workspace, nothing else |
| `retrieval.EvaluationSource` | the release gate and replay evaluation | one private candidate (`StageCandidate`) or one pinned release (`BaselineForEvaluation`) |

Every read goes through one SQL statement that applies approval, the release, lifecycle, withdrawal, quarantine and source revocation before any rank or count. The two sources differ only in which release they are bound to. They use the same `retrieval.Config`, so a candidate is scored with the algorithm that will serve it.

## Ranking modes

Set `SEARCH_MODE` on every process. An unknown value stops the process with `unknown SEARCH_MODE "<value>"`. Accepted values are `lexical` (or `fts`), `sections`, `vector` and `hybrid-rrf`.

| `SEARCH_MODE` | Behaviour |
|---|---|
| unset, `lexical` | PostgreSQL full-text search over whole items. The default. Candidates come from three index arms: the full-text index, a title trigram match, and identifier patterns on the body. Served filters run after that union, and the query over-fetches so a contract or lifecycle filter does not under-fill the limit. |
| `sections` | Section ranking: heading and title weighting, exact symbol matches, a coverage threshold that lets a query find nothing, `task_kind` as a ranking hint. `knowledge_context` always uses section ranking whatever the mode. |
| `vector`, `hybrid-rrf` | Section ranking fused with cosine over cached embeddings by reciprocal rank fusion (k = 60). Opt-in. Lexical stays the default until a held-out gain. |

Other variables: `SEARCH_SECTION_BYTES` (index-time section size, 256 to 16384, default 2048), `SEARCH_MIN_COVERAGE` (0 to 1, default 0.5), `SEARCH_VECTOR_STRICT=1`, `SEARCH_TEXT_SEARCH_CONFIG` (see below), `SEARCH_FRESHNESS_WEIGHT` and `SEARCH_AUTHORITY_WEIGHT` (0 to 10, default 0), and the graph expansion variables below.

### Text-search configuration (`retrieval.text_search_config`)

`SEARCH_TEXT_SEARCH_CONFIG` names the PostgreSQL text-search configuration of the workspace. Each process serves one workspace, so set it per workspace deployment. It must be a configuration PostgreSQL installs in `pg_catalog` (`simple`, `english`, `german`, `french`, `spanish` and the other built-in languages). Any other value stops the process, and PostgreSQL refuses a configuration it does not have. The default is `english`.

The configuration is used twice. At index time it builds the stored section vectors (`knowledge_sections.search_section`, `search_document`) and the item vector (`knowledge_search_index.document`). At query time it parses the query. **Changing it requires a reindex.** Set the variable on every process (API, MCP, worker and the release gate), then publish: the gate stages the candidate with the new configuration and promotion serves it. Until the next publication, rows built with the old configuration are matched by queries parsed with the new one, which loses stemmed matches. To see which configuration the served rows were built with:

```sql
SELECT search_config, count(*) FROM knowledge_sections WHERE workspace_id = '<ws>' GROUP BY 1;
```

A non-default configuration is part of `Config.Digest()` and of the release-gate evaluator digest, including in lexical mode, so a receipt is not reused across a change.

### Freshness and authority

`SEARCH_FRESHNESS_WEIGHT` adds `weight * 1/(1+days/90)` since the item's newest human review (0 when none is recorded). `SEARCH_AUTHORITY_WEIGHT` adds `weight * tier`, where human-reviewed is 1, machine-confirmed is 0.5 and anything else is 0. They apply to section ranking (`sections`, `vector`, `hybrid-rrf` and `knowledge_context`), not to the whole-item `lexical` mode. They only reorder sections that are already eligible. At the default of 0 they are left out of the configuration digest. Measure on your own benchmark before you raise them.

`retrieval.Config.ID()` is a log-safe identifier of the ranking (`kf34-sections-v3/<mode>/<digest12>`). The whole configuration, including weights, is in `Config.Digest()`. The release gate binds it into the evaluator digest of a receipt (`retrieval-v4/...`) for every mode, `lexical` included.

### Aliases (`x-akf-aliases`)

A concept can list other names in its frontmatter:

```yaml
x-akf-aliases: [NPP, Osko rail]
```

`kfactory validate` refuses a value that is not a list of at most 16 single-line strings of at most 80 bytes; duplicates and the title are dropped. Aliases are indexed with the title's weight in the whole-item and the section match documents, so `lexical` search finds "NPP" on the New Payments Platform page without a vector provider, and they count as exact symbols: a query that is a whole alias is an exact match. They are not part of the result shape. They take effect at the next publication, which rebuilds the release's index. The ranking version became `kf34-sections-v2` with this change.

### Graph expansion (ADR 0024)

`knowledge_context` can add items that the selected matches link to or share a contract entity with. It is **off by default** and applies to context assembly only: search and the release gate's search phase are unchanged. On the repository benchmark it raised recall but lowered the bundle precision proxy, so it did not pass the ADR 0024 adoption rule (see [Benchmark](#benchmark)). Turn it on for a workspace only after the same comparison on that workspace's own labelled cases passes. `kfactory eval ablate` measures it on task outcomes as well: on the 16 shipped execution cases it changed the context of 3 and no outcome, and ten relational cases check that it carries a linked fact to the agent (10 of 10 since a link brings the section it points at; 8 of 10 before), and five graph cases check links that are hard to read or rank (5 of 5) ([ADR 0029](../adr/0029-strategy-ablation-on-task-outcomes.md), [strategy ablation](execution-replay.md#strategy-ablation-advisory)).

| Variable | Meaning |
|---|---|
| `SEARCH_GRAPH_WEIGHT` | Above 0 turns expansion on (0 to 10, default 0). A related section scores `weight * max over paths(seed score * product of kind weights)`, plus its own section score when it is eligible on its own. |
| `SEARCH_GRAPH_KINDS` | `kind=weight,...` with weights 0 to 1; a bare kind means 1. Kinds are `links-to`, `implements`, `reads` and `shares-entity`. Default `links-to=1,implements=1,reads=1,shares-entity=0.5`. `supersedes` is stored but never followed and is refused here. |
| `SEARCH_GRAPH_DEPTH` | 1 (default) or 2 hops. Every intermediate item must itself be served. |
| `SEARCH_GRAPH_MAX_RELATED` | Most related items added per bundle, 0 to 8 (0 means the context section limit). |
| `SEARCH_GRAPH_PAGE_SECTIONS` | Leading sections of a page that a link without a fragment brings, 1 or 2 (default 2). 1 is the first version of expansion. A link with a fragment brings the section it names either way. |

Expansion is refused in `lexical` mode, because it extends a section ranking. Edges are derived at index time from the approved tree (`knowledge_edges`, at most 64 per item and at most two fragment links from one section to one page; extra edges are dropped with a log warning) and staged, promoted and pruned with the release. Claims extracted by a model make no edge. `lifecycle.graph_stop_entities` lists entity names, such as a shared `Money` type, that are too common to relate items by; it is part of the lifecycle policy version, so changing it needs a reindex.

What a neighbour brings depends on how it was reached: a link with a fragment (`page.md#backoff`) brings the section of that heading (GitHub-style anchor, resolved at index time; a fragment that names no heading counts as no fragment and is logged when the release is indexed), a link without one brings the page's first two sections (`SEARCH_GRAPH_PAGE_SECTIONS`), and `shares-entity` brings the first section. Any section that matches the query comes as well, and the section a fragment names is that page's first in the bundle. To point an agent at one part of a page, link to its heading.

Every link a Markdown reader renders makes an edge: inline and reference links, `<target>`, any title quoting. A link inside code or an HTML comment does not. A link to a page with `superseded_by` leads to the page that replaced it. Among related pages, those linked from the section in the bundle come before those linked elsewhere on the same page, and at depth 2 a page one link away comes before one two links away. A related or followed item in an open claim conflict sets status `conflicting` and the warning `open-conflict:<uri>`, as a match does.

`make demo-graph` prints the edges and the context of each case of the graph demo bundle (`examples/banking/graph-knowledge`), and fails if one is wrong.

Neighbours are read after all matches, through the same visibility statement as every other read, in the same snapshot, at most 50 rows per request, a fan-out of 64 edges per item per hop and a 5 second statement timeout. A related item has `reason: related` and its citation carries `edge_kind` (the kind of the last hop) and `seed_uri` (the matched item it was reached from). Warnings: `graph-index-incomplete` (the release has no edges, for example one indexed before edges existed; republish to fix) and `graph-pool-capped` (the 50-row read was full). At weight 0 the graph block is left out of `Config.Digest()` and bundles are byte-identical to a build without expansion (`TestGraphOffIsByteIdentical`).

### Standard work (ADR 0025)

A workspace can keep a short list of rules every agent should load, as the skill `skills/standard-work/SKILL.md`. It is an ordinary skill: human-signed, never auto-merged, and the curator marks every proposal that touches it as high risk. The release gate (`invalid-standard-work`) refuses a release whose standard work skill has scripts, assets, reference files, `allowed-tools`, a code block, more than 10 list items, a body over 1536 bytes, or a secret.

`SEARCH_STANDARD_WORK_URI` names it (`kb://<authority>/skills/standard-work`). It is **off by default**, and then left out of `Config.Digest()`. When it is set, a `knowledge_context` request with `include_standard_work: true` gets every section of that skill first, in document order, with `reason: standard`:

- It is read through the same visibility statement as every other section, from the bundle's release. A skill that is not served (not in the release, withdrawn, quarantined) is left out without a warning.
- It is charged to `token_budget` before any match and added whole or not at all. When it does not fit, it is left out with a `standard-work-omitted` warning. Its sections do not count against the 8-section limit, and links in it are not followed.
- It is not an answer: a bundle with nothing else is returned empty with `no_answer`. It is not a citation of what answered either: `ContextBundle.KnowledgeRefs()` and `sdk/go/akf` `Run.Context` leave it out of `knowledge_refs`, so it does not enter learning as knowledge a run used.
- Its text is untrusted reference data like every item: the bundle's `untrusted_content` and `notice` cover it, and instruction-like text is flagged.

### How a section is ranked

1. The query is cut to at most 12 distinct lower-case words (letters and digits only) and at most 8 exact symbols (camelCase and PascalCase names, `snake_case` and `UPPER_SNAKE`, dotted or hyphenated names such as `money.amount` or `movement-lifecycle-v1`).
2. SQL reads at most `pool` (100) visible sections that match a word or a symbol. The match document is the section (heading path weight A, body weight C) plus the item title (A) and description (B).
3. Go scores each section with fixed weights: text-search rank, title similarity, the share of query words matched (coverage), and exact whole-name symbol matches. A section is eligible when it holds an exact symbol, or when it matches at least `min_coverage` of the query words and at least one of them in the section itself, not only in the title.
4. Results sort by score, then URI, then ordinal. A search returns the best section of each item. The raw score is never returned: `rank` is an order, not a confidence.

## `knowledge_search`

Input is `query`, `type`, `limit`, `domain`, `task_kind` (`answer`, `procedure`, `data-access`: a ranking hint that never filters) and `release_session_id`. The output holds `results`, `release_sha`, `release_id`, `release_session_id`, `policy_version` (the lifecycle policy version), `ranking_version`, `mode` and `warnings`. A workspace that has published nothing yet answers with no results, an empty `release_sha` and the warning `no-active-release` on search, context and list, so an empty answer is not read as missing knowledge. Each result has a `rank` and, in section modes, `section_id` and `heading_path`, and its `snippet` is the matched section. `type` and `domain` filters are validated: an unknown value is an error, never a wider search. The query is at most 200 characters and `limit` is 1 to 20 (default 10).

`GET /v1/search` takes the same parameters. Search has no `revision` parameter: it always reads the active release. `knowledge_get` and `GET /v1/knowledge` accept a `revision`, which must equal the active release's SHA; there is no historical read.

## `knowledge_context` and `POST /v1/context`

```json
{"query": "how do I deduplicate movement events", "types": ["concept","skill","data-access"],
 "domain": "events", "task_kind": "procedure", "token_budget": 2000, "release_session_id": "<from an earlier response>", "include_standard_work": false}
```

Returns a `ContextBundle`: `release_sha`, `release_id`, `release_session_id`, `policy_version`, `ranking_version`, `mode`, `status`, `untrusted_content` (always true), `notice`, `items[]`, `citations[]`, `warnings[]`, `token_budget`, `budget_used`, `estimator` and `omitted_count`.

- Each item is a whole section: `uri`, `type`, `title`, `revision`, `section_id`, `heading_path`, `text`, `source_refs`, `trust_tier`, `stale`, `last_reviewed`, `warnings`, a `citation` id and a `reason` (`match`, `referenced`, `caveat`, `related` when graph expansion is on, or `standard` for the [standard work](#standard-work-adr-0025) skill). A data-access item carries its typed `data_access` contract, which describes access and was not executed.
- A citation is `{id, uri, release_sha, section_id, byte_start, byte_end}`, plus `edge_kind` and `seed_uri` on a `related` item. `text` is exactly bytes `byte_start` to `byte_end` of the item body at that revision. Sections are cut outside fenced code where they can be. A code block larger than a section is cut at line boundaries, and an item whose text starts or ends inside it carries `fence_open` (the opening fence line, with its info string) and `fence_close`: render them before and after `text` for balanced Markdown. `text` itself is never altered. `uri` and `release_sha` are the shape of an experience `knowledge_refs` entry, and `ContextBundle.KnowledgeRefs()` returns them.
- The budget is an estimate, not a tokenizer: `utf8-bytes/3`, rounded up per bundle, which over-counts English prose and code. `budget_used` is the estimate of the serialised bundle, citations, warnings and envelope included, and never exceeds `token_budget` (256 to 8000, default 2000). Sections are never cut: one that does not fit is skipped and counted in `omitted_count`.
- Advice is not returned without its caveat. The sections of an item whose heading names a caveat, limitation, warning, exception or similar are fetched with it, for every item that contributes a fragment (a referenced skill or data-access page included), in rank order and in batches. If they do not fit in the budget, the advice section is skipped too. An item whose caveat sections exceed what one read returns (500) is left out and named in a `caveats-incomplete:<uri>` warning. Caveats are looked up only for a section that still fits the remaining budget on its own, so a full bundle stops reading them; a section that cannot fit is left out without a lookup (and so without a `caveats-incomplete` warning). A request makes at most one caveat read per 10 candidates that fit on their own (at most 10 for the 100 candidates considered), plus one single-item retry per item in a batch that hits the 500-row bound. Item warnings (`stale`, `review-overdue`, `contract-review-overdue`, `open-conflict`, `instruction-like-text`, `sections-not-indexed`) travel with the text and are priced into the budget.
- Text that repeats another selected section (word four-gram overlap of 0.8 or more) is omitted once. Links in selected text to skills and data-access contracts of the same release are followed (at most 8), and those items appear once with reason `referenced`.
- `status` is `ok`, `no_answer` (nothing supported the query, or nothing fit the budget: see `warnings`) or `conflicting` (an item in the bundle is part of an open claim conflict: do not treat it as settled).
- Nothing is executed, fetched or queried. No model is called. There is no cache.

Errors use the standard `{code, message, request_id}` shape with a stable `code`: `invalid_request` (400), `revision_changed` (409), `retrieval_unavailable` (503), `vector_unavailable` (503, strict mode only), `payload_too_large` (413). The body of `POST /v1/context` is at most 16 KiB and unknown fields are refused, so there is no field that names a revision, candidate or workspace.

## Why an item did or did not come back (`kfactory explain`)

```sh
kfactory explain "settlement window cutoff" --target kb://payments/late-batches --limit 5
```

runs the same ranking as `knowledge_search` on the active release, with the configured mode and provider, and prints one JSON trace. `verdict` names the first stage that lost the target:

| Verdict | Meaning | Usual fix |
|---|---|---|
| `returned` | The target is within the limit; `rank` is its position. | None. |
| `below-limit` | Eligible but ranked past the limit; `above` names the items just ahead. | A clearer title or heading, an alias, or a narrower query. |
| `not-eligible` | Read, but no section holds an exact symbol or `min_coverage` of the query's words. `sections` lists each section's coverage, matched terms and `reason` (`below-coverage`, `no-section-match`). | An alias, or the missing words in a heading. |
| `not-in-pool` | Served, but no section matched the query, or the pool was full first (`pool_saturated`). | The words the agent uses are not in the item: add them or an alias. |
| `not-visible` | Not served at this release, or filtered out by type or domain: unknown, withdrawn, superseded, expired, quarantined or citing a revoked source. | Check `kfactory knowledge lifecycle` and the publication state. |

In the `vector` and `hybrid-rrf` modes `vector` says whether the vector path ran, the target's rank in the vector pool, its cosine, and whether `VectorMinCosine` cut it. The trace exposes the ranker's raw features, so it is an operator command only: no HTTP or MCP route returns it, and it writes nothing to the query log.

## Release sessions

`release_session_id` is the identifier of the release a response came from (the release id, or `sha:<sha>` for a fixture workspace). Send it back on later calls to stay on one release. Inside the same transaction as the read, the engine compares it with the active release. That transaction is a `REPEATABLE READ` snapshot: the release check and every row it reads come from one snapshot, so a promotion that commits during the read is not mixed into it. The read takes no lock on the workspace pointer. Searches never wait for candidate staging or for a promotion, and a promotion never waits for searches (ADR 0018). If the release changed, the call fails with `revision_changed` and the agent restarts. It is never answered from the old release. A session identifier is not a capability: it cannot name a historical release or a candidate, and an invented one fails the same way.

## Benchmark

`examples/banking/tests/retrieval-cases.json` holds 49 synthetic labelled queries over `examples/banking/tests/retrieval-corpus` (identifier 10, paraphrase 8, ambiguous 5, no-answer 6, stale or forbidden 5, multi-domain 5, relational 10; 24 held-out). A relational case (ADR 0024) needs a second page that shares few words with the query and is linked from a page that matches it; the kind is optional in other datasets. Each case has relevant URIs, forbidden URIs and an `expect_text` for answer support, which is reported apart from ranking. The golden labels never reach the curator prompt.

```bash
export AKF_TEST_ADMIN_DSN=... AKF_TEST_APP_DSN=...
go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v    # table and per-query rows
AKF_BENCH_OUT=/tmp/retrieval-report.json go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1
```

The JSON has every query's metrics (`hits`, `relevant`, `considered`, `first_rank`, results, section ids, forbidden returned) and both denominators. Precision@k divides by the results returned within the top k. No-answer cases are counted apart (`no_answer`) and are excluded from precision, recall, MRR and nDCG, which use the `answerable` denominator.

Measured on 2026-12-08 in a 4-core amd64 container against a local PostgreSQL 16, k = 5, indexed and read at the fixed clock 2026-11-30. The relational cases and the cross-links they rely on were added on that day, so these numbers are not comparable with earlier ones.

| Mode | Split | Answerable + no-answer | P@5 | R@5 | MRR | nDCG@5 | Critical R@5 | No-answer false positives | Forbidden returned | p50 / p95 latency |
|---|---|---|---|---|---|---|---|---|---|---|
| lexical (baseline) | all | 41 + 8 | 0.582 | 0.622 | 0.671 | 0.625 | 0.643 | 2 of 8 | 0 | 5.0 / 10.2 ms |
| lexical | held-out | 20 + 4 | 0.560 | 0.650 | 0.675 | 0.640 | 0.667 | 1 of 4 | 0 | 5.0 / 10.2 ms |
| sections | all | 41 + 8 | 0.696 | 0.841 | 0.915 | 0.850 | 0.714 | 0 of 8 | 0 | 6.3 / 12.1 ms |
| sections | held-out | 20 + 4 | 0.672 | 0.800 | 0.900 | 0.820 | 0.722 | 0 of 4 | 0 | 6.1 / 12.1 ms |

Acceptance rule (held-out, against the lexical baseline): critical recall@5 and MRR do not decrease, nothing forbidden is returned. Sections pass it (0.722 against 0.667, and 0.900 against 0.675). The existing evaluation `examples/banking/tests/cases.json` passes 9 of 11 under lexical and 10 of 11 under sections, with no case lost. Latency is measured, not a target. Latency never gates a release.

The same report scores `knowledge_context` with graph expansion off and on (`context-off`, `context-graph`, with `SEARCH_GRAPH_WEIGHT=1`, depth 1, default kinds and `SEARCH_GRAPH_MAX_RELATED=2`, chosen on the dev split only). Ranked URIs are the bundle's items in bundle order; the bundle precision proxy is the share of bundle sections whose URI is labelled relevant, over answerable cases with a non-empty bundle.

| Context | Split | R@5 | MRR | Critical R@5 | Bundle precision | No-answer false positives | Forbidden returned | p50 / p95 latency |
|---|---|---|---|---|---|---|---|---|
| expansion off | held-out | 0.812 | 0.900 | 0.750 | 0.760 | 0 of 4 | 0 | 5.8 / 8.6 ms |
| expansion on | held-out | 0.887 | 0.900 | 0.861 | 0.479 | 0 of 4 | 0 | 9.5 / 13.8 ms |
| expansion off | dev | 0.881 | 0.929 | 0.700 | 0.747 | 0 of 4 | 0 | 6.1 / 8.8 ms |
| expansion on | dev | 0.952 | 0.929 | 0.800 | 0.549 | 0 of 4 | 0 | 10.1 / 14.6 ms |

Expansion raises recall and critical recall and leaves MRR unchanged, as it must, because related items come after every match. It lowers the bundle precision proxy by over a third on held-out (about a quarter on dev), so it fails the ADR 0024 adoption rule and stays off. The precision figures were recorded for `graph-v2`, where a link without a fragment brings two sections of its target (0.501 held-out and 0.568 dev with the first version, or `SEARCH_GRAPH_PAGE_SECTIONS=1`); no fixture link has a fragment, so the fragment path has no benchmark result. `graph-v3` gives the same quality figures: this fixture has none of the link shapes it corrects, which `TestGraphCorrectnessEval` covers instead. The latency figures in the table were recorded with the first version. On 15,000 generated sections (`AKF_GRAPH_SCALE=1 go test ./internal/retrieval -run '^TestGraphExpansionLatencyAtScale$' -v`) a narrow context call took 4.4 s p50 off and 8.6 s p50 on in the same container, where each section-pool statement already takes about 2 s; a broad query whose matches fill the bundle makes no neighbour read.

Limits of these numbers: the corpus and the labels were written by the same hand, and the corpus descriptions paraphrase the page text, which helps any method that reads descriptions. 49 queries over 21 pages say which mode is better on this fixture, not how a mode performs on your knowledge. Replace the dataset with labelled queries from your own workspace before drawing a conclusion. The vector row of the test double (`Test34DBenchmarkIncludesTheTestOnlyVectorMode`) uses a fixed-vocabulary embedder written for the test. It checks fusion, filtering and fallback and says nothing about any real model: with it the no-answer false positives rise to 4 of 8, which is why the vector similarity floor (`vector_min_cosine`, fixed at 0.2 in `retrieval.DefaultConfig`) would need calibrating per model on the no-answer cases. It is not operator-configurable today.

### The release gate

Set `curation.retrieval_cases` to a dataset in the same format. The gate then stages the candidate as a private index, scores it and the pinned baseline with the same engine and configuration, and rejects the candidate with reason `critical-retrieval` if held-out critical recall@k or MRR is lower than the baseline, if any forbidden URI is returned for any query, or if no-answer false positives grow. With no baseline (bootstrap) only the forbidden rule applies. The dataset joins the dataset digest and the ranking configuration joins the evaluator digest, so a receipt is not reused after either changes. This is in addition to `curation.cases`, which stays required.

## Section index

`knowledge_sections` holds each section with its stored match vectors `search_section`, `search_document` and `search_config`, and `knowledge_embeddings` holds cached vectors. Sections are written with the item by every index path (fixture, candidate staging, promotion keeps them because they hang off the item row) and removed with it. Under forced RLS PostgreSQL cannot use a GIN index for `@@`, `%` or `ILIKE` on the app or operator role, because those operators are not leakproof, so the schema has none (ADR 0018). Item and section search read the rows of the searched revision through the `(workspace_id, git_sha)` index: every candidate arm of the item search is restricted to that revision, so a search never runs its match operators over other retained releases or staged candidates. The stored vectors keep that read cheap.

## Optional vector path

Off by default. `embeddings.provider` wires a hashing provider or an OpenAI-compatible HTTP provider (OpenAI, Azure OpenAI, Ollama, vLLM) and requires `embeddings.data_policy`. With the provider unset, `SEARCH_MODE=vector` and `hybrid-rrf` answer with the documented fallback. The contract is:

- `Embedder.Spec()` names model, version and dimension. `Config.VectorDataPolicy` is the operator's approval to send served section text and queries to that provider. Without it nothing is sent.
- `Engine.EmbedPending(ctx, source, limit)` embeds served sections that have no cached vector, skips any section that looks like it holds a secret, and stores vectors in `knowledge_embeddings` keyed by `(workspace, content digest, model, model version)` with the dimension and the data policy. A new model version, a different dimension or a changed section never reads an old vector. The cache holds numbers, not text.
- A query embeds only if it holds no secret-like value and no personal data (`policy.RedactPII`); otherwise the vector path reports `query-withheld` and the lexical ranking answers alone. Served section text is sent only after the same check, and a match is withheld rather than redacted onto the wire. Vector candidates are read by the same visibility statement as lexical ones, and fused with them (`1/(60+rank)`) only after both are filtered, so a withdrawn item cannot enter through either pool. Dimension 1536 uses the pgvector HNSW index (`knowledge_ann_embeddings`). The index scan is restricted to the workspace and the embedding spec and runs with `hnsw.ef_search` raised to the scan cap (at most 1000) and `hnsw.iterative_scan = relaxed_order` for that transaction only (each set in a savepoint, so an older pgvector without the setting still answers). `Embedded` counts visible embedded sections, as the exact scan does. When the ANN read returns fewer visible sections than the exact scan would (`min(fetch, embedded)`, where fetch is the exact scan's `min(vector_scan_cap, max(2*pool, pool+50))`), the exact `real[]` scan answers. Vectors outlive releases and HNSW is approximate, so a short ANN pool is treated as a miss, not an answer (ADR 0022). When the sections of the nearest digests are more than the scan cap, the cut keeps the nearest by exact cosine. The lexical and the vector pool must come from the same release, or the query fails with `revision_changed` (HTTP 409) rather than fusing two releases. Every read runs in one snapshot transaction, and refuses a row whose revision is not the release it was checked against. Every other dimension stays in `knowledge_embeddings` (`real[]`). For those dimensions an exact scan orders the visible embedded sections by pgvector distance and returns the nearest `min(vector_scan_cap, max(2*pool, pool+50))`. Cosine is computed in SQL, in float64, for both paths, and only section ids, text and scores leave the database, never vectors. The visible and embedded section counts behind `vector-index-incomplete` and `vector-scan-capped` are one statement, cached per process for a minute per release, spec, filters and caller tags, and cleared when the process stores embeddings. They decide warnings only. `vector-scan-capped` still means more embedded sections than `vector_scan_cap`.
- Unavailable (no provider, no approval, provider error, wrong dimension, nothing embedded for the current spec): by default the query is answered by section ranking, `mode` says `sections` and `warnings` has `vector-unavailable:<reason>`. With `SEARCH_VECTOR_STRICT=1` it is an error (503 `vector_unavailable`). A response never says `vector` unless the vector pool was used. `vector-index-incomplete` marks a partly embedded index.

Egress and personal data:

- `embeddings.allowed_hosts` pins the provider host. With it set, a `base_url` (or `AKF_EMBEDDINGS_BASE_URL`) whose host is not listed stops the process at startup and the client refuses the call. Set it in production; without it the process starts with a warning outside dev mode.
- Unless `embeddings.allow_personal_data` is true (default `false`), a section or query that holds personal data (see [security](../security.md#personal-data-and-provider-egress)) is sent as its redacted view, for example `[redacted-email]`. The section still gets a vector. A secret still withholds the text. Vectors are cached by section digest, so after turning the flag on, bump `embeddings.model_version` to re-embed.
- `embeddings.data_policy` is a label for the provider's data terms. It is required and stored on every vector row, and nothing is sent while it is empty. It does not change what is sent.

Do not enable it until a benchmark built from your own queries shows a held-out gain with no-answer and forbidden rates held.

## execution replay on this engine

Execution replay reads through exactly this path: `replay.RetrievalReader{Engine, Source: retrieval.EvaluationSource(reader)}` calls `Engine.Context` for the task prompt, once on the pinned baseline and once on the candidate, with the engine the gate uses. It measures whether an agent completes a task with what came back. The ranking benchmark above measures which pages come back, and the two are separate gates. See [Execution replay](execution-replay.md).

## For execution replay and remote MCP

- Candidate and baseline reads: `index.Service.StageCandidate` and `index.Service.BaselineForEvaluation` return an `index.EvaluationReader`. Wrap it with `retrieval.EvaluationSource` and call `retrieval.Engine.Search` or `Context` with the engine the gate uses (`publication.Service.Retrieval`, built from `retrieval.FromEnv`). Do not build a second ranking.
- Identifiers a receipt can bind: `retrieval.RankingVersion`, `retrieval.Config.Digest()` and `ID()`, and the benchmark file digest (already in the publication dataset digest).
- Public surfaces take `retrieval.Public` (`Search`, `Context`, `Mode`). It has no method that takes a source, revision or candidate.
- Replay: `ContextBundle.Citations` and `KnowledgeRefs()` give the URI, release SHA and byte span of every fragment used.
- Tables: `knowledge_sections`, `knowledge_embeddings`. Functions: `index.PublishedReader.SectionPool`, `index.EvaluationReader.SectionPool`, `VectorPool`, `PendingEmbeddings`, `StoreEmbeddings`.
