# ADR 0010: Connector SDK and source ACL tags

## Status

Accepted. The tag rule for a caller with no tags is superseded by [ADR 0014](0014-tagged-objects-restricted-by-default.md).

## Context

GitHub, Notion and Slack already share one read-only connector contract. New providers need the same cursor, allowlist, secret reference, rate limit and pin rules without a second implementation of them. Workspace shareability is not an end-user ACL. A later provider can name principals. Those tags must not hide objects that are shareable today.

## Decision

The contract is `sdk/go/akfsource`. `internal/ingestion` aliases it, so the existing connectors implement the SDK without a behaviour change. Providers register a builder. The factory resolves `env:NAME` and `oauth:NAME` and passes the secret only into that builder.

`source_objects.authz_tags` defaults to empty. `source_access_allowed` is unchanged for an untagged object. A caller token may carry `authz_tags`. Overlap is required when the caller has tags and the object has tags. `acl: mapped` also hides a tagged object from a caller with no tags. GitHub, Notion and Slack stay `acl: workspace`.

A snapshot is stored only when it has a source id, location, version or etag, and a `sha256` digest. The sync cursor is written in the same transaction as the page, which is the `Checkpoint` rule.

SharePoint is the first wiki connector. It is read-only, app-only (client secret or certificate), and limited to one site. Delta queries and site pages feed the same contract. Item eTags are the pin. Graph principals become authz tags and the source defaults to `acl: mapped`. Text extraction covers site pages, docx and pdf inside the byte cap, and refuses a pdf that carries script, launch, embedded-file or encryption markers.

`POST /v1/sources/{id}/events` verifies an HMAC over `timestamp.body`, rejects a stale timestamp, dedupes on the payload digest, and enqueues a sync for that source only.

## Consequences

Empty tags do not change search, publication or revocation for GitHub, Notion and Slack. A mapped SharePoint object is not visible to the workspace reader until a token's tags overlap. `acl:unknown` is the fail-closed tag and cannot be granted to a token. Credentials remain references. Connectors stay read-only. The webhook does not fetch a provider and does not accept a bearer token in place of the HMAC.
