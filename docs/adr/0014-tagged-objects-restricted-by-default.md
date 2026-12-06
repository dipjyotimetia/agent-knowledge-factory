# ADR 0014: Tagged source objects are restricted by default

## Status

Accepted. Amends the tag rule of [ADR 0010](0010-connector-sdk.md).

## Context

ADR 0010 let a caller that presents no `authz_tags` see a tagged object unless the source was `acl: mapped`. The default is `acl: workspace`, so a tagged object of such a source, and every item derived from it, was visible to every workspace member and passed the publication gate. SharePoint with an explicit `acl: workspace` was the concrete case. Site pages were also stored with no tags, so they looked workspace-wide even though the connector could not read their ACL.

## Decision

Migration `032_source_acl_default_deny.sql` replaces `source_access_allowed`. An object with non-empty `authz_tags` is visible only to a caller whose tags overlap, whatever the `acl` mode. The shareability, permission-check, revocation and deletion predicates are unchanged. An untagged object is unchanged.

The one opt-out is `acl: workspace-open` (column `source_connections.acl_untagged_open`). It restores the previous workspace decision for that source: a caller with no tags sees tagged objects, and a caller with tags is still narrowed. Operators set it knowingly, only for content that is meant for every workspace member. It cannot be combined with `mapped` (a CHECK enforces this) or with `default_authz_tags`.

Every path that runs without caller tags (the release gate, promotion's link check, baseline evaluation, rollback, governance scans and withdrawal lifting) is the untagged reader. A tagged object therefore fails those gates closed unless the source is `workspace-open`. No path gets a "see everything" bypass, so restricted content still cannot enter a workspace-wide index.

SharePoint site pages are stored as `acl:unknown`. The Graph v1.0 `sitePage` resource the connector reads has no permission list, so a page cannot be mapped. A page is hidden in `workspace` and `mapped` and visible only on `workspace-open`. A SharePoint source also always refetches instead of reusing a stored snapshot, because a stored snapshot carries no tags.

GitHub, Notion and Slack have no per-object ACL API. They may declare static `default_authz_tags`, which restrict the whole source. Reconcile retags stored objects when the set changes.

## Consequences

This is a security fix and is not config-gated. A deployment that relied on the old default (SharePoint with `acl: workspace` and tagged documents, or site pages) loses those objects for untagged callers. A release that still cites them fails promotion with the source gate until the items are removed or the source is set to `workspace-open`. GitHub, Notion and Slack objects stay untagged unless `default_authz_tags` is set, so their decision does not change.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. The `acl: workspace-open` opt-out (column `source_connections.acl_untagged_open`) was removed with the upgrade path it served. Only the default-deny modes `workspace` and `mapped` remain: a tagged object is never shown to a caller without overlapping tags, and SharePoint site pages (`acl:unknown`) are never visible. The consequence about deployments that relied on the old default describes history only.
