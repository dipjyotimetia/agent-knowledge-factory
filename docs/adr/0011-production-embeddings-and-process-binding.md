# ADR 0011: Production embeddings, one process per workspace, and OTLP

**Status:** Accepted
**Date:** 2026-12-02
**Supersedes in part:** the "vector is not adopted" consequence of [ADR 0006](0006-retrieval-sections-and-vector.md)

## Context

ADR 0006 left a real embedding model and pgvector as a later decision, kept lexical search as the default, and computed cosine in Go over a `real[]` cache. The factory also ran one worker that could read any workspace a token named, and it did not export traces. Evaluation ran when a case file was configured, and the result was easy to miss on an update that had no case file.

## Decision

1. **Providers.** `internal/embeddings` is the provider interface the retrieval engine already calls. `openai` posts to an OpenAI-compatible `/embeddings` URL, so one client covers OpenAI, Azure OpenAI, and a loopback Ollama or vLLM. The base URL, model, dimensions and model version are configuration. `hash` stays in-process for tests. A provider is off until configured, and it refuses to run without `embeddings.data_policy`. Text that matches a secret rule is withheld and is not sent. The API key is `env:NAME` and is never stored in Git.
2. **pgvector.** Migration 028 enables the extension and adds `knowledge_ann_embeddings`, a forced-RLS table with an HNSW index on `vector(1536)`. The `real[]` cache remains for every other dimension. Dimension 1536 is the OpenAI-compatible default. Neighbour reads for that dimension use the index and still apply the same visibility statement before a section is returned. Per-update evaluation phases are migration 029. Numbers 026 and 027 belong to the connector pull request that merges first.
3. **Default search stays lexical.** `SEARCH_MODE=hybrid` (the hashed-token rerank) was removed and now fails at startup. `SEARCH_MODE=hybrid-rrf` (and `vector`) is reciprocal rank fusion of the lexical pool and the embedding pool. The held-out comparison is `evaluations.CompareBenchmark` plus a strict held-out gain in critical recall or MRR, reported by the benchmark test. A gain is required before an operator sets `hybrid-rrf`. The comparison does not change the default by itself.
4. **Re-embed.** `ReembedWorkspaceWorkflow` embeds pending served sections in batches, heartbeats, and keys the cache by model version. A new version embeds again. Section text stays in the activity.
5. **One process, one workspace.** `AKF_WORKSPACE_ID` binds factoryd and the worker. (`kfactory serve` was removed: factoryd is the only HTTP entrypoint.) A token for another workspace is rejected at config load. A request or activity that names another workspace is refused. Helm and Compose show one deployment per workspace.
6. **OTLP only.** Traces and metrics export when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. Spans carry the request id and the route. They do not carry queries, knowledge text or credentials. Langfuse and LangSmith are not integrated.
7. **Per-update evals.** A knowledge update and a publish record an evaluation run (`update` or `publish`). A configured evaluation suite with at least one critical documentation-gap case is required: publication rejects a missing, unreadable or malformed suite, or one with no critical case, and there is no non-blocking `not-configured` mode (`internal/publication/service.go`). The critical-regression gate runs and its result is recorded.

## Consequences

- CI uses `pgvector/pgvector:pg18` (`pg19` since [ADR 0022](0022-postgresql-19-and-ann-recall.md), which also backfills the ANN table and makes a short ANN pool fall back to the exact scan). A database without the extension cannot apply migration 028.
- Lexical receipts are unchanged because the default mode is unchanged.
- Hash embeddings are not evidence that hybrid-rrf should become the default.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. pgvector and `knowledge_ann_embeddings` are created by the baseline, not by migration 028, and the hashed-token mode named in decision 3 no longer exists in the code: an unknown `SEARCH_MODE`, including `hybrid`, stops the process like any other unknown value.
