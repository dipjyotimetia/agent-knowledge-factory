-- Source ACL tags. Empty tags preserve the workspace shareability decision.
-- A caller who presents akf.authz_tags sees a tagged object only when the
-- sets overlap. A source with acl_enforced hides a tagged object from a
-- caller who presents no tags. An untagged object is never hidden by this
-- predicate. The cursor cap grows so a provider delta token can be stored;
-- the cursor remains server-side and is still never logged.

ALTER TABLE source_objects
    ADD COLUMN authz_tags text[] NOT NULL DEFAULT '{}';

CREATE FUNCTION akf_authz_tags_ok(tags text[]) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE tag text;
BEGIN
    IF tags IS NULL OR cardinality(tags) > 32 THEN
        RETURN false;
    END IF;
    FOREACH tag IN ARRAY tags LOOP
        IF tag !~ '^[a-z0-9][a-z0-9_.:@/-]{0,127}$' THEN
            RETURN false;
        END IF;
    END LOOP;
    RETURN true;
END $$;

ALTER TABLE source_objects
    ADD CONSTRAINT source_objects_authz_tags_shape CHECK (akf_authz_tags_ok(authz_tags));

GRANT EXECUTE ON FUNCTION akf_authz_tags_ok(text[]) TO akf_app;

ALTER TABLE source_connections
    ADD COLUMN acl_enforced boolean NOT NULL DEFAULT false;

ALTER TABLE source_connections DROP CONSTRAINT source_connections_credential_ref_env;
ALTER TABLE source_connections ADD CONSTRAINT source_connections_credential_ref_form
    CHECK (credential_ref = '' OR credential_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$') NOT VALID;
ALTER TABLE source_connections VALIDATE CONSTRAINT source_connections_credential_ref_form;

ALTER TABLE source_checkpoints DROP CONSTRAINT source_checkpoints_cursor_check;
ALTER TABLE source_checkpoints ADD CONSTRAINT source_checkpoints_cursor_check CHECK (length(cursor) <= 16000);

-- The one permission decision, now with an optional tag overlap. Serving,
-- publication, evaluation and rollback still call this function. The first
-- three predicates are the KF-31 decision. The last predicate is the tag
-- rule and is true for every object that has no tags.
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
        (
            NOT COALESCE((SELECT c.acl_enforced FROM source_connections c WHERE c.workspace_id = ws AND c.source_id = sid), false)
            AND coalesce(current_setting('akf.authz_tags', true), '') = ''
        )
        OR NOT EXISTS (
            SELECT 1 FROM source_objects o
            WHERE o.workspace_id = ws AND o.source_id = sid AND o.location = loc
              AND cardinality(o.authz_tags) > 0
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
