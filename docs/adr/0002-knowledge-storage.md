# ADR 0002: Knowledge storage

**Status:** Accepted  
**Date:** 2026-11-23

## Context

Agents need a diffable, reviewable corpus. Inventing a private file format would split the ecosystem. OKF v0.3 already models provenance, trust, freshness, lifecycle, and attestation. Agent Skills already model procedures as directories with `SKILL.md` frontmatter.

## Decision

- Concepts are Open Knowledge Format v0.3 Markdown.
- Procedures are Agent Skills (a directory containing `SKILL.md`, optional `scripts/`, `references/`, and `assets/`).
- Git is the source of truth for approved content and its history.
- PostgreSQL 18 (PostgreSQL 19 since [ADR 0022](0022-postgresql-19-and-ann-recall.md)) stores operational state (gaps, proposals, audit) and a full-text index that can be rebuilt from Git.
- No graph database in v1. Trigram similarity is a lexical aid. An earlier change added an optional local hash rerank (`SEARCH_MODE=hybrid`), later removed for lack of held-out gain. pgvector stays an opt-in script and is not installed by the migrations. (Superseded on this point by migration 028 and [ADR 0011](0011-production-embeddings-and-process-binding.md): pgvector is now required and the migrations install it.)

## Consequences

Validators follow the published OKF v0.3 and Agent Skills specifications, including the rules those specs leave optional. Scripts inside a skill are indexed as untrusted files and are never executed by the factory.

## Update (2026-12)

Migrations were squashed into a baseline split by subsystem; `migrations/001_foundation.sql` installs pgvector.
