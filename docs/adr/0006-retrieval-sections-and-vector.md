# ADR 0006: Section retrieval, context assembly and the optional vector path

**Status:** Accepted  
**Date:** 2026-11-30  
**Supersedes in part:** the retrieval consequences of [ADR 0004](0004-search.md)

## Context

Full-text search over whole items returns a page, not the passage that answers. The 64-bucket hashed-token reranker reorders those hits by token overlap and cannot recall by meaning. KF-35 (replay evaluation) and KF-37 (remote conformance) need a retrieval whose candidate and baseline are ranked by the same code, and agents need bounded, cited text rather than whole documents. V2 forbids a mandatory extension, a paid model or a remote service.

## Decision

1. **Sections are indexed with the item.** `internal/knowledge/sections` cuts a body at Markdown headings and then at paragraph, line and rune boundaries into sections of at most 2 KiB. A section is the exact byte range of the body, with a heading path, an ordinal, a content digest and a stable id (`s<ordinal>-<digest12>`). The rows hang off the item, so they follow it through promotion and are removed with it.
2. **One engine, two sources.** `internal/retrieval.Engine` ranks. `Public` (active release only) is the only capability an HTTP or MCP surface holds. `EvaluationSource` (one private candidate or one pinned release) is held only by publication and replay. Both run the same ranking and the same `Config`, whose digest joins the evaluator digest of a receipt.
3. **Filter, then rank.** All visibility (approval, release, lifecycle, withdrawal, quarantine, source revocation, workspace) is one SQL fragment applied before ranking and before counts. Ranking is a bounded pool of at most 100 sections scored by fixed weights, with ties broken by URI and ordinal. A coverage threshold lets a query find nothing.
4. **Context is assembled, not generated.** `knowledge.context` returns whole sections under a conservative `utf8-bytes/3` budget, keeps caveats with the advice they qualify, dedupes overlap, follows links to skills and contracts of the same release, and marks everything untrusted. No model is called and nothing is executed. There is no cache: a revocation must be seen by the next read.
5. **Vector is opt-in and not adopted.** The vector path is reciprocal rank fusion (k = 60) of the lexical pool and a cosine pool over embeddings cached in `knowledge_embeddings`, stored as `real[]` so no extension is needed (superseded on this point by migration 028 and [ADR 0011](0011-production-embeddings-and-process-binding.md): the database now requires pgvector, and the `real[]` cache stays beside the HNSW table), filtered by the same statement before fusion, keyed by content digest, model, version and dimension, and written only with an operator-built provider and an approved data policy. When it cannot answer, the response is labelled `sections` with a warning, or an error in strict mode.
6. **The gate measures.** A labelled benchmark (dataset, k, split, exact denominators, no-answer apart, forbidden exposure, latency) is scored for the baseline and the candidate. Held-out critical recall and MRR must not fall, and nothing forbidden may be returned.

## Consequences

- Section ranking passes the acceptance rule on the fixture (held-out critical recall@5 0.917 against 0.750, MRR 1.000 against 0.767, no forbidden result) at about twice the median latency of full text. The fixture is small and written by the same hand as its labels, so this is evidence that the design works, not a quality claim for any workspace.
- The vector path is **not** adopted as a default and the shipped binaries do not enable it. No real embedding model has been benchmarked, so there is no held-out evidence that it improves retrieval. The only vector numbers come from a fixed-vocabulary test double and show a higher no-answer false positive rate. Adopting it needs a workspace benchmark with a gain on the held-out split, a calibrated `vector_min_cosine`, a data-policy decision for the provider, and, past a few thousand sections, a decision on pgvector or another index, because cosine is computed in Go over a bounded scan.
- `hybrid` was kept as an alias of `hashed-token`. On the fixture it is no better than full text on recall and lower on MRR, and it is documented as token overlap.
- Update: the hashed-token mode (`SEARCH_MODE=hashed-token`, alias `hybrid`) was removed for lack of held-out gain; both names now fail at startup and name `sections` or `hybrid-rrf`.
- Items indexed before migration 019 read as one labelled section until their workspace publishes again.
- Revisiting: add a CLI to run `EmbedPending`, a lifecycle-aware cache of query embeddings (only with a revocation story), and per-workspace benchmark generation from `retrieval-failure` gaps.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. Every item gets its sections at index time, so the note about items indexed before migration 019 no longer applies. The hashed-token mode and its `hybrid` alias are gone from the code, and those names fail as unknown modes, not with a special error.
