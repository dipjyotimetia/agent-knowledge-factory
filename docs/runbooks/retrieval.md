# Retrieval and context assembly (KF-34)

This runbook covers ranking modes, the section index, `knowledge.context`, release sessions, the benchmark and the optional vector path. The security properties are in [Security](../security.md#retrieval-and-context-kf-34). The decision records are [ADR 0006](../adr/0006-retrieval-sections-and-vector.md) and [ADR 0018](../adr/0018-snapshot-reads-and-stored-match-vectors.md) (snapshot reads, stored match vectors, text-search configuration).

## What is served

One engine, `internal/retrieval`, ranks and assembles. It reads through a `Source`:

| Source | Built by | Can read |
|---|---|---|
| `retrieval.PublishedSource` (held by `retrieval.Public`) | factoryd, the MCP stdio server | the active release of the caller's workspace, nothing else |
| `retrieval.EvaluationSource` | the release gate and replay evaluation | one private candidate (`StageCandidate`) or one pinned release (`BaselineForEvaluation`) |

Every read goes through one SQL statement that applies approval, the release, lifecycle, withdrawal, quarantine and source revocation before any rank or count. The two sources differ only in which release they are bound to. They use the same `retrieval.Config`, so a candidate is scored with the algorithm that will serve it.

## Ranking modes

Set `SEARCH_MODE` on every process. An unknown value stops the process. `hashed-token` and its alias `hybrid` were removed (no held-out gain over lexical; see the benchmark below as last measured) and now stop the process with an error that names `sections` and `hybrid-rrf`.

| `SEARCH_MODE` | Behaviour |
|---|---|
| unset, `lexical` | PostgreSQL full-text search over whole items. The default. Results are identical to earlier releases, plus additive fields. Candidates come from three index arms: the full-text index, a title trigram match, and identifier patterns on the body. Served filters run after that union, and the query over-fetches so a contract or lifecycle filter does not under-fill the limit. |
| `sections` | Section ranking: heading and title weighting, exact symbol matches, a coverage threshold that lets a query find nothing, `task_kind` as a ranking hint. `knowledge.context` always uses section ranking whatever the mode. |
| `vector`, `hybrid-rrf` | Section ranking fused with cosine over cached embeddings by reciprocal rank fusion (k = 60). Opt-in. Lexical stays the default until a held-out gain. |

Other variables: `SEARCH_SECTION_BYTES` (index-time section size, 256 to 16384, default 2048), `SEARCH_MIN_COVERAGE` (0 to 1, default 0.5), `SEARCH_VECTOR_STRICT=1`, `SEARCH_TEXT_SEARCH_CONFIG` (see below), `SEARCH_FRESHNESS_WEIGHT` and `SEARCH_AUTHORITY_WEIGHT` (0 to 10, default 0).

### Text-search configuration (`retrieval.text_search_config`)

`SEARCH_TEXT_SEARCH_CONFIG` names the PostgreSQL text-search configuration of the workspace. Each process serves one workspace, so set it per workspace deployment. It must be a configuration PostgreSQL installs in `pg_catalog` (`simple`, `english`, `german`, `french`, `spanish` and the other built-in languages). Any other value stops the process, and PostgreSQL refuses a configuration it does not have. The default is `english`, which is what every release before migration 034 was indexed with.

The configuration is used twice. At index time it builds the stored section vectors (`knowledge_sections.search_section`, `search_document`) and the item vector (`knowledge_search_index.document`). At query time it parses the query. **Changing it requires a reindex.** Set the variable on every process (API, MCP, worker and the release gate), then publish: the gate stages the candidate with the new configuration and promotion serves it. Until the next publication, rows built with the old configuration are matched by queries parsed with the new one, which loses stemmed matches. To see which configuration the served rows were built with:

```sql
SELECT search_config, count(*) FROM knowledge_sections WHERE workspace_id = '<ws>' GROUP BY 1;
```

A non-default configuration is part of `Config.Digest()` and of the release-gate evaluator digest, including in lexical mode, so a receipt is not reused across a change.

### Freshness and authority

`SEARCH_FRESHNESS_WEIGHT` adds `weight * 1/(1+days/90)` since the item's newest human review (0 when none is recorded). `SEARCH_AUTHORITY_WEIGHT` adds `weight * tier`, where human-reviewed is 1, machine-confirmed is 0.5 and anything else is 0. They apply to section ranking (`sections`, `vector`, `hybrid-rrf` and `knowledge.context`), not to the whole-item `lexical` mode. They only reorder sections that are already eligible. At the default of 0 they are left out of the configuration digest, so the default ranking and existing receipts are unchanged. Measure on your own benchmark before you raise them.

`retrieval.Config.ID()` is a log-safe identifier of the ranking (`kf34-sections-v1/<mode>/<digest12>`). The whole configuration, including weights, is in `Config.Digest()`. The release gate binds it into the evaluator digest of a receipt, except for the default `lexical` mode, which keeps its earlier identifier so an upgrade does not invalidate receipts.

### How a section is ranked

1. The query is cut to at most 12 distinct lower-case words (letters and digits only) and at most 8 exact symbols (camelCase and PascalCase names, `snake_case` and `UPPER_SNAKE`, dotted or hyphenated names such as `money.amount` or `movement-lifecycle-v1`).
2. SQL reads at most `pool` (100) visible sections that match a word or a symbol. The match document is the section (heading path weight A, body weight C) plus the item title (A) and description (B).
3. Go scores each section with fixed weights: text-search rank, title similarity, the share of query words matched (coverage), and exact whole-name symbol matches. A section is eligible when it holds an exact symbol, or when it matches at least `min_coverage` of the query words and at least one of them in the section itself, not only in the title.
4. Results sort by score, then URI, then ordinal. A search returns the best section of each item. The raw score is never returned: `rank` is an order, not a confidence.

## `knowledge.search`

Unchanged input (`query`, `type`, `limit`, `revision`) and additive input `domain`, `task_kind` (`answer`, `procedure`, `data-access`: a ranking hint that never filters) and `release_session_id`. The output keeps `results` and adds `release_sha`, `release_id`, `release_session_id`, `policy_version` (the lifecycle policy version), `ranking_version`, `mode` and `warnings`. Each result adds `rank` and, in section modes, `section_id` and `heading_path`, and its `snippet` is the matched section. `type` and `domain` filters are validated: an unknown value is an error, never a wider search. The query is at most 200 characters and `limit` is 1 to 20 (default 10).

`GET /v1/search` takes the same parameters. A request that names `revision` keeps its earlier meaning (it must equal the active SHA, otherwise 404) and is answered by the whole-item search.

## `knowledge.context` and `POST /v1/context`

```json
{"query": "how do I deduplicate movement events", "types": ["concept","skill","data-access"],
 "domain": "events", "task_kind": "procedure", "token_budget": 2000, "release_session_id": "<from an earlier response>"}
```

Returns a `ContextBundle`: `release_sha`, `release_id`, `release_session_id`, `policy_version`, `ranking_version`, `mode`, `status`, `untrusted_content` (always true), `notice`, `items[]`, `citations[]`, `warnings[]`, `token_budget`, `budget_used`, `estimator` and `omitted_count`.

- Each item is a whole section: `uri`, `type`, `title`, `revision`, `section_id`, `heading_path`, `text`, `source_refs`, `trust_tier`, `stale`, `last_reviewed`, `warnings`, a `citation` id and a `reason` (`match`, `referenced` or `caveat`). A data-access item carries its typed `data_access` contract, which describes access and was not executed.
- A citation is `{id, uri, release_sha, section_id, byte_start, byte_end}`. `text` is exactly bytes `byte_start` to `byte_end` of the item body at that revision. `uri` and `release_sha` are the shape of an experience `knowledge_refs` entry, and `ContextBundle.KnowledgeRefs()` returns them.
- The budget is an estimate, not a tokenizer: `utf8-bytes/3`, rounded up per bundle, which over-counts English prose and code. `budget_used` is the estimate of the serialised bundle, citations, warnings and envelope included, and never exceeds `token_budget` (256 to 8000, default 2000). Sections are never cut: one that does not fit is skipped and counted in `omitted_count`.
- Advice is not returned without its caveat. The sections of an item whose heading names a caveat, limitation, warning, exception or similar are fetched with it. If they do not fit, the advice section is skipped too. Item warnings (`stale`, `review-overdue`, `contract-review-overdue`, `open-conflict`, `instruction-like-text`, `sections-not-indexed`) travel with the text and are priced into the budget.
- Text that repeats another selected section (word four-gram overlap of 0.8 or more) is omitted once. Links in selected text to skills and data-access contracts of the same release are followed (at most 8), and those items appear once with reason `referenced`.
- `status` is `ok`, `no_answer` (nothing supported the query, or nothing fit the budget: see `warnings`) or `conflicting` (an item in the bundle is part of an open claim conflict: do not treat it as settled).
- Nothing is executed, fetched or queried. No model is called. There is no cache.

Errors use the V2 shape with a stable `code`: `invalid_request` (400), `revision_changed` (409), `retrieval_unavailable` (503), `vector_unavailable` (503, strict mode only), `payload_too_large` (413). The body of `POST /v1/context` is at most 16 KiB and unknown fields are refused, so there is no field that names a revision, candidate or workspace.

## Release sessions

`release_session_id` is the identifier of the release a response came from (the release id, or `sha:<sha>` for a fixture workspace). Send it back on later calls to stay on one release. Inside the same transaction as the read, the engine compares it with the active release. That transaction is a `REPEATABLE READ` snapshot: the release check and every row it reads come from one snapshot, so a promotion that commits during the read is not mixed into it. The read takes no lock on the workspace pointer. Searches never wait for candidate staging or for a promotion, and a promotion never waits for searches (ADR 0018). If the release changed, the call fails with `revision_changed` and the agent restarts. It is never answered from the old release. A session identifier is not a capability: it cannot name a historical release or a candidate, and an invented one fails the same way.

## Benchmark

`examples/banking/tests/retrieval-cases.json` holds 39 synthetic labelled queries over `examples/banking/tests/retrieval-corpus` (identifier 10, paraphrase 8, ambiguous 5, no-answer 6, stale or forbidden 5, multi-domain 5; 19 held-out). Each case has relevant URIs, forbidden URIs and an `expect_text` for answer support, which is reported apart from ranking. The golden labels never reach the curator prompt.

```bash
export AKF_TEST_ADMIN_DSN=... AKF_TEST_APP_DSN=...
go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v    # table and per-query rows
AKF_BENCH_OUT=/tmp/retrieval-report.json go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1
```

The JSON has every query's metrics (`hits`, `relevant`, `considered`, `first_rank`, results, section ids, forbidden returned) and both denominators. Precision@k divides by the results returned within the top k. No-answer cases are counted apart (`no_answer`) and are excluded from precision, recall, MRR and nDCG, which use the `answerable` denominator.

Measured on 2026-11-30 on an arm64 laptop against a local PostgreSQL, k = 5, indexed and read at the fixed clock 2026-11-30:

| Mode | Split | Answerable + no-answer | P@5 | R@5 | MRR | nDCG@5 | Critical R@5 | No-answer false positives | Forbidden returned | p50 / p95 latency |
|---|---|---|---|---|---|---|---|---|---|---|
| lexical (baseline) | all | 31 + 8 | 0.609 | 0.726 | 0.726 | 0.716 | 0.722 | 2 of 8 | 0 | 3.6 / 8.6 ms |
| lexical | held-out | 15 + 4 | 0.613 | 0.767 | 0.767 | 0.746 | 0.750 | 1 of 4 | 0 | 4.2 / 8.6 ms |
| sections | all | 31 + 8 | 0.730 | 0.984 | 0.984 | 0.976 | 0.944 | 0 of 8 | 0 | 6.5 / 26.8 ms |
| sections | held-out | 15 + 4 | 0.763 | 0.967 | 1.000 | 0.976 | 0.917 | 0 of 4 | 0 | 6.2 / 26.8 ms |

Acceptance rule (held-out, against the lexical baseline): critical recall@5 and MRR do not decrease, nothing forbidden is returned. Sections pass it (0.917 against 0.750, and 1.000 against 0.767). The existing evaluation `examples/banking/tests/cases.json` passes 9 of 11 under lexical and 10 of 11 under sections, with no case lost. Latency is measured, not a target: the section path costs roughly twice the lexical path at the median on this corpus. Latency never gates a release.

Limits of these numbers: the corpus and the labels were written by the same hand, and the corpus descriptions paraphrase the page text, which helps any method that reads descriptions. 39 queries over 21 pages say which mode is better on this fixture, not how a mode performs on your knowledge. Replace the dataset with labelled queries from your own workspace before drawing a conclusion. The removed hashed-token rerank measured no better than lexical on recall and lower on MRR (held-out MRR 0.683 against 0.767), which is why it was removed. The vector row of the test double (`Test34DBenchmarkIncludesTheTestOnlyVectorMode`) uses a fixed-vocabulary embedder written for the test. It checks fusion, filtering and fallback and says nothing about any real model: with it the no-answer false positives rise to 4 of 8, which is why `vector_min_cosine` has to be calibrated per model on the no-answer cases.

### The release gate

Set `curation.retrieval_cases` to a dataset in the same format. The gate then stages the candidate as a private index, scores it and the pinned baseline with the same engine and configuration, and rejects the candidate with reason `critical-retrieval` if held-out critical recall@k or MRR is lower than the baseline, if any forbidden URI is returned for any query, or if no-answer false positives grow. With no baseline (bootstrap) only the forbidden rule applies. The dataset joins the dataset digest and the ranking configuration joins the evaluator digest, so a receipt is not reused after either changes. This is in addition to `curation.cases`, which stays required.

## Section index and upgrade

Migration 034 adds the stored match vectors `search_section`, `search_document` and `search_config` to `knowledge_sections` and backfills them with the vectors the read used to compute, so rankings are unchanged. A migration role that is subject to row-level security backfills nothing. Those rows are still served through a fallback that computes the old vectors at read time, and the next publication writes them. Under forced RLS PostgreSQL does not use the GIN indexes for `@@`, `%` or `ILIKE` on the app role, because those operators are not leakproof. Section search therefore reads the release's sections, and the stored vectors keep that read cheap (ADR 0018).

Migration 019 adds `knowledge_sections` and `knowledge_embeddings`. Sections are written with the item by every index path (fixture, candidate staging, promotion keeps them because they hang off the item row) and removed with it. An item indexed before the migration has no section rows. Section reads treat it as one bounded legacy section (the first 1500 characters) and label it `sections-not-indexed`. The next publication of the workspace writes real sections. Rollback of the migration: stop using `SEARCH_MODE` values other than `lexical`, and drop the two tables. No earlier table changed except an added unique key on `(workspace_id, id)` of `knowledge_items`.

## Optional vector path

Off by default. `embeddings.provider` wires a hashing provider or an OpenAI-compatible HTTP provider (OpenAI, Azure OpenAI, Ollama, vLLM) and requires `embeddings.data_policy`. With the provider unset, `SEARCH_MODE=vector` and `hybrid-rrf` answer with the documented fallback. The contract is:

- `Embedder.Spec()` names model, version and dimension. `Config.VectorDataPolicy` is the operator's approval to send served section text and queries to that provider. Without it nothing is sent.
- `Engine.EmbedPending(ctx, source, limit)` embeds served sections that have no cached vector, skips any section that looks like it holds a secret, and stores vectors in `knowledge_embeddings` keyed by `(workspace, content digest, model, model version)` with the dimension and the data policy. A new model version, a different dimension or a changed section never reads an old vector. The cache holds numbers, not text.
- A query embeds only if it holds no secret-like value. Served section text is sent only after the same check, and a match is withheld rather than redacted onto the wire. Vector candidates are read by the same visibility statement as lexical ones, and fused with them (`1/(60+rank)`) only after both are filtered, so a withdrawn item cannot enter through either pool. Dimension 1536 uses the pgvector HNSW index (`knowledge_ann_embeddings`, migration 028). The index scan is restricted to the workspace and the embedding spec and runs with `hnsw.ef_search` raised to the scan cap (at most 1000) and `hnsw.iterative_scan = relaxed_order` for that transaction only (each set in a savepoint, so an older pgvector without the setting still answers). `Embedded` counts visible embedded sections, as the exact scan does. When the ANN read returns fewer visible sections than the exact scan would (`min(fetch, embedded)`, where fetch is the exact scan's `min(vector_scan_cap, max(2*pool, pool+50))`), the exact `real[]` scan answers. Vectors outlive releases and HNSW is approximate, so a short ANN pool is treated as a miss, not an answer (ADR 0022). When the sections of the nearest digests are more than the scan cap, the cut keeps the nearest by exact cosine. Migration 038 copies 1536-dimension vectors cached before migration 028 into the ANN table. The lexical and the vector pool must come from the same release, or the query fails with `revision_changed` (HTTP 409) rather than fusing two releases. Every read runs in one snapshot transaction, and refuses a row whose revision is not the release it was checked against. Every other dimension stays in `knowledge_embeddings` (`real[]`). For those dimensions an exact scan orders the visible embedded sections by pgvector distance and returns the nearest `min(vector_scan_cap, max(2*pool, pool+50))`. Cosine is computed in SQL, in float64, for both paths, and only section ids, text and scores leave the database, never vectors. The visible and embedded section counts behind `vector-index-incomplete` and `vector-scan-capped` are one statement, cached per process for a minute per release, spec, filters and caller tags, and cleared when the process stores embeddings. They decide warnings only. `vector-scan-capped` still means more embedded sections than `vector_scan_cap`.
- Unavailable (no provider, no approval, provider error, wrong dimension, nothing embedded for the current spec): by default the query is answered by section ranking, `mode` says `sections` and `warnings` has `vector-unavailable:<reason>`. With `SEARCH_VECTOR_STRICT=1` it is an error (503 `vector_unavailable`). A response never says `vector` unless the vector pool was used. `vector-index-incomplete` marks a partly embedded index.

Egress and personal data:

- `embeddings.allowed_hosts` pins the provider host. With it set, a `base_url` (or `AKF_EMBEDDINGS_BASE_URL`) whose host is not listed stops the process at startup and the client refuses the call. Set it in production; without it the process starts with a warning outside dev mode.
- Unless `embeddings.allow_personal_data` is true (default `false`), a section or query that holds personal data (see [security](../security.md#personal-data-and-provider-egress)) is sent as its redacted view, for example `[redacted-email]`. The section still gets a vector. A secret still withholds the text. Vectors are cached by section digest, so after turning the flag on, bump `embeddings.model_version` to re-embed.
- `embeddings.data_policy` is a label for the provider's data terms. It is required and stored on every vector row, and nothing is sent while it is empty. It does not change what is sent.

Do not enable it until a benchmark built from your own queries shows a held-out gain with no-answer and forbidden rates held.

## KF-35 replay on this engine

Execution replay (KF-35) reads through exactly this path: `replay.RetrievalReader{Engine, Source: retrieval.EvaluationSource(reader)}` calls `Engine.Context` for the task prompt, once on the pinned baseline and once on the candidate, with the engine the gate uses. It measures whether an agent completes a task with what came back. The ranking benchmark above measures which pages come back, and the two are separate gates. See [Execution replay](execution-replay.md).

## For KF-35 and KF-37

- Candidate and baseline reads: `index.Service.StageCandidate` and `index.Service.BaselineForEvaluation` return an `index.EvaluationReader`. Wrap it with `retrieval.EvaluationSource` and call `retrieval.Engine.Search` or `Context` with the engine the gate uses (`publication.Service.Retrieval`, built from `retrieval.FromEnv`). Do not build a second ranking.
- Identifiers a receipt can bind: `retrieval.RankingVersion`, `retrieval.Config.Digest()` and `ID()`, and the benchmark file digest (already in the publication dataset digest).
- Public surfaces take `retrieval.Public` (`Search`, `Context`, `Mode`). It has no method that takes a source, revision or candidate.
- Replay: `ContextBundle.Citations` and `KnowledgeRefs()` give the URI, release SHA and byte span of every fragment used.
- Tables: `knowledge_sections`, `knowledge_embeddings`. Functions: `index.PublishedReader.SectionPool`, `index.EvaluationReader.SectionPool`, `VectorPool`, `PendingEmbeddings`, `StoreEmbeddings`.
