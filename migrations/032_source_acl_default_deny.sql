-- Tagged source objects are restricted by default. Before this migration a
-- source that did not enforce ACLs (acl: workspace, the default) showed a
-- tagged object to every caller who presented no authz tags, so restricted
-- content and the knowledge derived from it reached every workspace member.
--
-- Now an object with non-empty authz_tags is visible only to a caller whose
-- tags overlap, whatever the acl mode, unless the operator configured the
-- source with acl: workspace-open (acl_untagged_open). That opt-out keeps the
-- previous workspace decision: a caller with no tags sees a tagged object and
-- a caller with tags is still narrowed. An untagged object is unchanged.
--
-- Callers that run without tags (publication gate, promotion, baseline
-- evaluation, rollback, governance scans) are the untagged reader, so a
-- tagged object fails those gates closed unless the source is
-- workspace-open. The first three predicates (shareability, permission check,
-- revocation and deletion) are copied unchanged from migration 026.

ALTER TABLE source_connections
    ADD COLUMN acl_untagged_open boolean NOT NULL DEFAULT false;

ALTER TABLE source_connections
    ADD CONSTRAINT source_connections_acl_mode CHECK (NOT (acl_enforced AND acl_untagged_open));

CREATE OR REPLACE FUNCTION source_access_allowed(ws text, sid text, loc text) RETURNS boolean
LANGUAGE sql VOLATILE AS $$
    SELECT EXISTS (
        SELECT 1 FROM source_connections c
        WHERE c.workspace_id = ws AND c.source_id = sid AND c.workspace_shareable AND c.retired_at IS NULL
          AND (c.shareable_until IS NULL OR c.shareable_until > clock_timestamp()))
    AND EXISTS (
        SELECT 1 FROM source_access_state a
        WHERE a.workspace_id = ws AND a.source_id = sid AND a.state = 'allow' AND a.expires_at > clock_timestamp())
    AND NOT EXISTS (
        SELECT 1 FROM source_objects o JOIN source_connections c ON (c.workspace_id, c.source_id) = (o.workspace_id, o.source_id)
        WHERE o.workspace_id = ws AND o.source_id = sid AND o.location = loc
          AND (o.state = 'revoked' OR (o.state = 'deleted' AND c.withdraw_on_delete)))
    AND (
        NOT EXISTS (
            SELECT 1 FROM source_objects o
            WHERE o.workspace_id = ws AND o.source_id = sid AND o.location = loc
              AND cardinality(o.authz_tags) > 0
        )
        OR (
            coalesce(current_setting('akf.authz_tags', true), '') = ''
            AND COALESCE((SELECT c.acl_untagged_open AND NOT c.acl_enforced FROM source_connections c
                          WHERE c.workspace_id = ws AND c.source_id = sid), false)
        )
        OR (
            coalesce(current_setting('akf.authz_tags', true), '') <> ''
            AND EXISTS (
                SELECT 1 FROM source_objects o
                WHERE o.workspace_id = ws AND o.source_id = sid AND o.location = loc
                  AND o.authz_tags && string_to_array(current_setting('akf.authz_tags', true), ',')
            )
        )
    )
$$;

-- A SharePoint site page has no readable ACL. Earlier versions stored it
-- untagged under acl: workspace, which made it workspace-wide. Store the
-- fail-closed tag now instead of waiting for the page to change.
UPDATE source_objects o SET authz_tags = '{acl:unknown}'
FROM source_connections c
WHERE c.workspace_id = o.workspace_id AND c.source_id = o.source_id AND c.provider = 'sharepoint'
  AND o.location LIKE 'sharepoint://%/pages/%' AND cardinality(o.authz_tags) = 0;
