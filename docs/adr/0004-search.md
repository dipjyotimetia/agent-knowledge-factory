# ADR 0004: Search

**Status:** Accepted  
**Date:** 2026-11-23

## Context

The first retrieval question is whether an agent sees the approved revision of the right document, not whether a vector index can paraphrase it.

## Decision

- Default retrieval is PostgreSQL full text search (`english` configuration) plus title trigram and heading text.
- Queries are filtered by workspace and by the published Git SHA before ranking.
- Draft, deprecated, superseded, and unapproved rows are excluded from the default search.
- Stale but still approved documents may be returned with a warning. A `stale_after` value that does not parse is treated as not fresh. Staleness is decided when the item is read, with the service clock, from the stored `stale_after`, so a date that passes after publication is reported without a new release.
- Query logs used later for retrieval tuning must be redacted before they are sent to a curator.

## Consequences

The index is disposable. Rebuilding it from the published Git tree is the recovery path. Publication stages a candidate SHA and promotes it in a later transaction, so a failed evaluation leaves the previous published SHA in place. `SEARCH_MODE=hybrid` (An earlier change) reranked the same filtered hits locally; it was removed for lack of held-out gain (see [ADR 0006](0006-retrieval-sections-and-vector.md)).

Section retrieval (see [ADR 0006](0006-retrieval-sections-and-vector.md)) keeps these rules and adds section ranking, a bounded context bundle and an opt-in vector path. Full text remains the default.

## Update (2026-12)

The hashed-token mode is gone from the code; `hybrid` fails as an unknown `SEARCH_MODE`. Search takes no `revision` pin: it always reads the active release, and `knowledge_get` reads a pinned revision.
