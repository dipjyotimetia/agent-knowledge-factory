# ADR 0021: Bulk import is an offline operator converter that writes drafts

**Status:** Accepted
**Date:** 2026-12-06

## Context

Existing enterprise content (wikis, Markdown, HTML, Word, PDF) reached the
published knowledge only through gap, curator, pull request and merge, one item
at a time. A new workspace starts empty and stays empty for a long time. The
bundle format is Markdown with OKF v0.3 frontmatter, and docx and PDF text
extraction lived inside the SharePoint connector.

The factory's boundaries still apply: Git is the source of truth, a person
merges, task agents and the MCP surface have no Git write tools, content from
documents is untrusted, and nothing in a document is executed.

## Decision

1. `kfactory import` is a local operator command. It converts files on the
   local disk into OKF concepts in a local checkout of the knowledge repository.
   It never writes to Git, pushes, opens a pull request, calls a model, fetches
   a URL or executes input. It is not exposed through the HTTP API, MCP,
   workflows or the worker. A person reviews, commits and opens the pull
   request. Publication validates the merged tree as usual, except that a
   `status: draft` item carrying `x-akf-import` needs no grounding: it is not
   served. Promoting it to `stable` must be grounded like any other change,
   at bootstrap too.
2. Every imported concept is `status: draft` with no `verified` event, so
   retrieval does not serve it until a reviewer promotes it to `stable` in a
   reviewed change. Status, verification and other frontmatter in a source file
   are dropped.
3. Provenance goes in the `x-akf-import` extension (label-relative source path,
   SHA-256 of the input bytes, import time, redacted rule names). It does not go
   in `sources:`: publication accepts a `sources` resource only when it is
   registered evidence, and an import path is not evidence. A reviewer who
   grounds an item adds a `sources` entry for a registered source.
4. An owner is required for every item. The run writes nothing unless every
   generated item passes the OKF parser, the sections splitter, the secret scan
   and the lifecycle checks against the rest of the checkout.
5. Secrets are rejected by default. `--redact-secrets` replaces matching lines
   and rescans. Only rule names are reported.
6. docx, PDF and page-HTML text extraction moves to
   `internal/knowledge/textextract`, shared by the SharePoint connector and the
   importer, with the same bounds and no external tools. SharePoint behaviour is
   unchanged.
7. HTML is converted with the `golang.org/x/net/html` parser (already a module
   dependency, now direct) to a conservative Markdown subset. Only absolute
   `http`, `https` and `mailto` links survive.

## Consequences

- A workspace can be seeded in one reviewed pull request, and the content is
  searchable only after a person promotes it.
- Imported drafts carry no authority: no registered source, unverified trust
  tier. Grounding them is review work.
- Re-running the import is idempotent: paths are deterministic, unchanged
  sources are not rewritten, and files the importer did not create are never
  overwritten.
- No database, migration or configuration change. Nothing changes for
  deployments that do not run the command.
