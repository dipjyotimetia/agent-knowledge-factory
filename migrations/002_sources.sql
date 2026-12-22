-- Sources: connections, snapshots, connector state and the one access decision.

-- ===========================================================================
-- Sources: connections, snapshots, connector state and the access decision
-- ===========================================================================

-- A credential is always a reference (env: or oauth:), never the secret.
CREATE TABLE source_connections (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    provider TEXT NOT NULL,
    scope JSONB NOT NULL,
    credential_ref TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    source_id text CHECK (source_id IS NULL OR source_id ~ '^[a-z0-9][a-z0-9_.-]{0,62}$'),
    connection_ref text NOT NULL DEFAULT '' CHECK (length(connection_ref) <= 400),
    mode text NOT NULL DEFAULT 'pinned' CHECK (mode IN ('pinned', 'tracked')),
    default_classification text NOT NULL DEFAULT 'secondary' CHECK (default_classification IN ('contract', 'policy', 'secondary')),
    workspace_shareable boolean NOT NULL DEFAULT false,
    shareable_until timestamptz,
    permission_ttl_seconds integer NOT NULL DEFAULT 86400 CHECK (permission_ttl_seconds BETWEEN 60 AND 604800),
    poll_interval_seconds integer NOT NULL DEFAULT 900 CHECK (poll_interval_seconds >= 60),
    withdraw_on_delete boolean NOT NULL DEFAULT false,
    config_digest text NOT NULL DEFAULT '',
    retired_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    acl_enforced boolean NOT NULL DEFAULT false,
    webhook_secret_ref text NOT NULL DEFAULT ''
        CHECK (webhook_secret_ref = '' OR webhook_secret_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$'),
    CONSTRAINT source_connections_credential_ref_not_secret CHECK (credential_ref !~ '-----BEGIN'),
    CONSTRAINT source_connections_workspace_id_unique UNIQUE (workspace_id, id),
    CONSTRAINT source_connections_source_unique UNIQUE (workspace_id, source_id),
    CONSTRAINT source_connections_credential_ref_form
        CHECK (credential_ref = '' OR credential_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$')
);

-- Identity is (workspace, connection, location, version), so two connections
-- that expose the same path never overwrite each other. A snapshot of an
-- unregistered source is not authority until a fetch proves it.
CREATE TABLE source_snapshots (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    connection_id UUID REFERENCES source_connections (id),
    location TEXT NOT NULL,
    digest TEXT NOT NULL,
    revision TEXT NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL,
    acl JSONB NOT NULL DEFAULT '{}'::jsonb,
    content TEXT NOT NULL,
    classification TEXT NOT NULL DEFAULT 'secondary',
    expires_at TIMESTAMPTZ,
    source_id text,
    identity_state text NOT NULL DEFAULT 'unregistered' CHECK (identity_state IN ('unregistered', 'proven')),
    original_digest text NOT NULL DEFAULT '',
    permission_status text NOT NULL DEFAULT 'unknown' CHECK (permission_status IN ('granted', 'denied', 'unknown')),
    permission_proof text NOT NULL DEFAULT 'none' CHECK (permission_proof IN ('provider', 'attestation', 'none')),
    provider_metadata jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(provider_metadata) = 'object' AND pg_column_size(provider_metadata) <= 4096),
    fetched_at timestamptz,
    batch_id uuid,
    purged_at timestamptz,
    purge_reason text NOT NULL DEFAULT '' CHECK (purge_reason ~ '^[a-z0-9-]{0,48}$'),
    -- The words of the body, to find the documents a gap is about. It is
    -- generated, so emptying the body empties it too. The length keeps it
    -- under PostgreSQL's 1 MiB limit whatever the script of the text.
    search tsvector NOT NULL GENERATED ALWAYS AS (to_tsvector('english'::regconfig, left(content, 100000))) STORED,
    CONSTRAINT source_snapshots_workspace_id_unique UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
CREATE UNIQUE INDEX source_snapshots_unconnected ON source_snapshots (workspace_id, location, revision) WHERE connection_id IS NULL;
CREATE UNIQUE INDEX source_snapshots_identity ON source_snapshots (workspace_id, connection_id, location, revision) WHERE connection_id IS NOT NULL;
CREATE INDEX source_snapshots_source ON source_snapshots (workspace_id, source_id, location);

-- A stored version never changes. Its classification is the operator's, not the
-- source's, and follows the configuration. Retention and revocation may empty
-- the body.
-- An emptied body is restored only after retention (purged_at stays NULL); a
-- revocation purge is final.
CREATE FUNCTION source_snapshots_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.workspace_id, OLD.location, OLD.revision, OLD.digest, OLD.connection_id, OLD.source_id, OLD.identity_state)
        IS DISTINCT FROM (NEW.workspace_id, NEW.location, NEW.revision, NEW.digest, NEW.connection_id, NEW.source_id, NEW.identity_state) THEN
        RAISE EXCEPTION 'a source snapshot version is immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.content <> '' AND NEW.content <> '' AND OLD.content <> NEW.content THEN
        RAISE EXCEPTION 'a source snapshot body is immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.purged_at IS NOT NULL AND NEW.content <> '' THEN
        RAISE EXCEPTION 'a purged source snapshot body cannot be restored' USING ERRCODE = '23514';
    END IF;
    IF OLD.purged_at IS NOT NULL AND NEW.purged_at IS DISTINCT FROM OLD.purged_at THEN
        RAISE EXCEPTION 'a purge receipt is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER source_snapshots_guard BEFORE UPDATE ON source_snapshots
    FOR EACH ROW EXECUTE FUNCTION source_snapshots_guard();

-- Per-source position. cursor is an opaque provider value (it may be a delta
-- token) that only the server reads and never logs. It advances in the same
-- transaction as the page's snapshots, changes and tombstones.
CREATE TABLE source_checkpoints (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    source_id text NOT NULL,
    cursor text NOT NULL DEFAULT '' CHECK (length(cursor) <= 16000),
    head text NOT NULL DEFAULT '' CHECK (length(head) <= 200),
    scan_batch_id uuid,
    scanning boolean NOT NULL DEFAULT false,
    full_scan boolean NOT NULL DEFAULT false,
    flag text NOT NULL DEFAULT '' CHECK (flag ~ '^[a-z0-9-]{0,48}$'),
    scans bigint NOT NULL DEFAULT 0,
    full_rescans bigint NOT NULL DEFAULT 0,
    last_scan_at timestamptz,
    last_success_at timestamptz,
    last_error_code text NOT NULL DEFAULT '' CHECK (last_error_code ~ '^[a-z0-9-]{0,48}$'),
    consecutive_failures integer NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, source_id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);

-- Source ACL tags. A caller who presents akf.authz_tags sees a tagged object
-- only when the sets overlap (see source_access_allowed).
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

-- The current known state of each object. It is what a change is compared
-- with, and the seen marker is how a complete listing proves a deletion.
CREATE TABLE source_objects (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    source_id text NOT NULL,
    location text NOT NULL CHECK (length(location) BETWEEN 1 AND 1000),
    state text NOT NULL CHECK (state IN ('active', 'deleted', 'revoked')),
    version text NOT NULL DEFAULT '',
    content_id text NOT NULL DEFAULT '',
    digest text NOT NULL DEFAULT '',
    snapshot_id uuid,
    last_seen_batch uuid,
    updated_at timestamptz NOT NULL DEFAULT now(),
    authz_tags text[] NOT NULL DEFAULT '{}',
    PRIMARY KEY (workspace_id, source_id, location),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id),
    FOREIGN KEY (workspace_id, snapshot_id) REFERENCES source_snapshots (workspace_id, id) ON DELETE SET NULL (snapshot_id),
    CONSTRAINT source_objects_authz_tags_shape CHECK (akf_authz_tags_ok(authz_tags))
);

-- Append-only record of what a scan observed.
CREATE TABLE source_changes (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    source_id text NOT NULL,
    location text NOT NULL CHECK (length(location) BETWEEN 1 AND 1000),
    version text NOT NULL CHECK (length(version) BETWEEN 1 AND 200),
    kind text NOT NULL CHECK (kind IN ('upsert', 'delete', 'permission-change')),
    state text NOT NULL DEFAULT 'recorded' CHECK (state IN ('recorded', 'rejected')),
    reject_code text NOT NULL DEFAULT '' CHECK (reject_code ~ '^[a-z0-9-]{0,48}$'),
    detail text NOT NULL DEFAULT '' CHECK (detail ~ '^[a-z0-9-]{0,48}$'),
    digest text NOT NULL DEFAULT '',
    content_id text NOT NULL DEFAULT '',
    previous_version text NOT NULL DEFAULT '',
    previous_digest text NOT NULL DEFAULT '',
    snapshot_id uuid,
    batch_id uuid,
    observed_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, source_id, location, version, kind),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id),
    FOREIGN KEY (workspace_id, snapshot_id) REFERENCES source_snapshots (workspace_id, id) ON DELETE SET NULL (snapshot_id)
);
CREATE INDEX source_changes_order ON source_changes (workspace_id, recorded_at, id);

-- The HTTP request ledger of one sync run. requests_used moves forward only
-- through a reservation made before the request, and the limit is a CHECK.
CREATE TABLE source_sync_runs (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    source_id text NOT NULL,
    trigger text NOT NULL CHECK (trigger IN ('schedule', 'operator', 'test')),
    request_limit integer NOT NULL CHECK (request_limit >= 0),
    requests_used integer NOT NULL DEFAULT 0 CHECK (requests_used >= 0 AND requests_used <= request_limit),
    pages integer NOT NULL DEFAULT 0,
    changes_recorded integer NOT NULL DEFAULT 0,
    snapshots_stored integer NOT NULL DEFAULT 0,
    started_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    outcome text NOT NULL DEFAULT 'running' CHECK (outcome IN ('running', 'complete', 'partial', 'failed')),
    error_code text NOT NULL DEFAULT '' CHECK (error_code ~ '^[a-z0-9-]{0,48}$'),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
CREATE INDEX source_sync_runs_recent ON source_sync_runs (workspace_id, source_id, started_at DESC);

-- The single permission state of a source. A row says what the last check
-- proved and until when. No row, an unknown state or an expired row all deny.
CREATE TABLE source_access_state (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    source_id text NOT NULL,
    state text NOT NULL CHECK (state IN ('allow', 'deny', 'unknown')),
    reason_code text NOT NULL DEFAULT '' CHECK (reason_code ~ '^[a-z0-9-]{0,48}$'),
    proof text NOT NULL DEFAULT 'none' CHECK (proof IN ('provider', 'attestation', 'none')),
    checked_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    last_error_code text NOT NULL DEFAULT '' CHECK (last_error_code ~ '^[a-z0-9-]{0,48}$'),
    consecutive_failures integer NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    version bigint NOT NULL DEFAULT 1,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, source_id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);

-- Signed source webhooks. A receipt is the payload digest, so a replay of the
-- same body is one sync request. The secret, the cursor and the body are not
-- stored here.
CREATE TABLE source_webhook_receipts (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    source_id text NOT NULL,
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, source_id, payload_digest),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);

CREATE TABLE source_sync_requests (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    source_id text NOT NULL,
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    locations text[] NOT NULL DEFAULT '{}',
    kind text NOT NULL DEFAULT 'upsert' CHECK (kind IN ('upsert', 'delete', 'permission-change')),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
CREATE INDEX source_sync_requests_pending ON source_sync_requests (workspace_id, source_id) WHERE state = 'pending';

-- The one permission decision. Serving, publication, evaluation and rollback
-- all ask this function, so they cannot disagree. A source may be shared when
--   * the operator configured it as workspace-shareable and the attestation, if
--     any, has not expired,
--   * the last permission check says allow and has not expired,
--   * the object is not revoked, and is not a known deletion of a source that
--     withdraws on delete, and
--   * the object has no authz tags, or the caller's tags overlap them. A caller
--     with no tags never sees a tagged object.
-- Unknown, absent and expired all mean no. Row-level security applies to the
-- caller, so another workspace's state is invisible. loc may be empty for a
-- source-level question. Callers that run without tags (publication gate,
-- promotion, baseline evaluation, rollback, governance scans) are the untagged
-- reader, so a tagged object fails those gates closed.
CREATE FUNCTION source_access_allowed(ws text, sid text, loc text) RETURNS boolean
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
            coalesce(current_setting('akf.authz_tags', true), '') <> ''
            AND EXISTS (
                SELECT 1 FROM source_objects o
                WHERE o.workspace_id = ws AND o.source_id = sid AND o.location = loc
                  AND o.authz_tags && string_to_array(current_setting('akf.authz_tags', true), ',')
            )
        )
    )
$$;
