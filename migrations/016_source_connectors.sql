-- KF-31 incremental source connectors, drift detection and the source access
-- state that serving, publication, evaluation and rollback all consult.
--
-- Additive. Nothing here rewrites an earlier migration or grandfathers old
-- data: a legacy snapshot keeps identity_state='legacy' and is not authority
-- until a fetch proves it, and a release without a manifest has no reverse
-- links, so a revocation holds the workspace instead of guessing.

ALTER TABLE source_connections
    ADD COLUMN source_id text CHECK (source_id IS NULL OR source_id ~ '^[a-z0-9][a-z0-9_.-]{0,62}$'),
    ADD COLUMN connection_ref text NOT NULL DEFAULT '' CHECK (length(connection_ref) <= 400),
    ADD COLUMN mode text NOT NULL DEFAULT 'pinned' CHECK (mode IN ('pinned', 'tracked')),
    ADD COLUMN default_classification text NOT NULL DEFAULT 'secondary' CHECK (default_classification IN ('contract', 'policy', 'secondary')),
    ADD COLUMN workspace_shareable boolean NOT NULL DEFAULT false,
    ADD COLUMN shareable_until timestamptz,
    ADD COLUMN permission_ttl_seconds integer NOT NULL DEFAULT 86400 CHECK (permission_ttl_seconds BETWEEN 60 AND 604800),
    ADD COLUMN poll_interval_seconds integer NOT NULL DEFAULT 900 CHECK (poll_interval_seconds >= 60),
    ADD COLUMN withdraw_on_delete boolean NOT NULL DEFAULT false,
    ADD COLUMN config_digest text NOT NULL DEFAULT '',
    ADD COLUMN retired_at timestamptz,
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE source_connections ADD CONSTRAINT source_connections_workspace_id_unique UNIQUE (workspace_id, id);
ALTER TABLE source_connections ADD CONSTRAINT source_connections_source_unique UNIQUE (workspace_id, source_id);
-- A credential is always a reference. Existing rows are not rewritten.
ALTER TABLE source_connections ADD CONSTRAINT source_connections_credential_ref_env
    CHECK (credential_ref = '' OR credential_ref ~ '^env:[A-Za-z_][A-Za-z0-9_]{0,63}$') NOT VALID;

ALTER TABLE source_snapshots
    ADD COLUMN source_id text,
    ADD COLUMN identity_state text NOT NULL DEFAULT 'legacy' CHECK (identity_state IN ('legacy', 'proven')),
    ADD COLUMN original_digest text NOT NULL DEFAULT '',
    ADD COLUMN permission_status text NOT NULL DEFAULT 'unknown' CHECK (permission_status IN ('granted', 'denied', 'unknown')),
    ADD COLUMN permission_proof text NOT NULL DEFAULT 'none' CHECK (permission_proof IN ('provider', 'attestation', 'none')),
    ADD COLUMN provider_metadata jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(provider_metadata) = 'object' AND pg_column_size(provider_metadata) <= 4096),
    ADD COLUMN fetched_at timestamptz,
    ADD COLUMN batch_id uuid,
    ADD COLUMN purged_at timestamptz,
    ADD COLUMN purge_reason text NOT NULL DEFAULT '' CHECK (purge_reason ~ '^[a-z0-9-]{0,48}$');
ALTER TABLE source_snapshots ADD FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id);
-- Identity is (workspace, connection, location, version). The old
-- (workspace, location, revision) key let two connections that expose the same
-- path overwrite each other.
ALTER TABLE source_snapshots DROP CONSTRAINT source_snapshots_workspace_id_location_revision_key;
CREATE UNIQUE INDEX source_snapshots_unconnected ON source_snapshots (workspace_id, location, revision) WHERE connection_id IS NULL;
CREATE UNIQUE INDEX source_snapshots_identity ON source_snapshots (workspace_id, connection_id, location, revision) WHERE connection_id IS NOT NULL;
CREATE INDEX source_snapshots_source ON source_snapshots (workspace_id, source_id, location);

-- A stored version never changes. Retention and revocation may empty the body.
-- An emptied body is restored only after retention (purged_at stays NULL); a
-- revocation purge is final.
CREATE FUNCTION source_snapshots_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.workspace_id, OLD.location, OLD.revision, OLD.digest, OLD.classification, OLD.connection_id, OLD.source_id, OLD.identity_state)
        IS DISTINCT FROM (NEW.workspace_id, NEW.location, NEW.revision, NEW.digest, NEW.classification, NEW.connection_id, NEW.source_id, NEW.identity_state) THEN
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

-- Per-source position. cursor is an opaque provider value that only the
-- server reads. It advances in the same transaction as the page's snapshots,
-- changes and tombstones.
CREATE TABLE source_checkpoints (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    source_id text NOT NULL,
    cursor text NOT NULL DEFAULT '' CHECK (length(cursor) <= 2000),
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
    PRIMARY KEY (workspace_id, source_id, location),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id),
    FOREIGN KEY (workspace_id, snapshot_id) REFERENCES source_snapshots (workspace_id, id) ON DELETE SET NULL (snapshot_id)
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

-- Reverse links from an item of one release to the exact source and snapshot
-- behind it. Keyed by release and URI, so a rollback to an old release finds
-- the links that were true when that release was installed. A revoked link
-- is permanent for that release.
CREATE TABLE knowledge_source_links (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    source_id text NOT NULL,
    location text NOT NULL CHECK (length(location) BETWEEN 1 AND 1000),
    version text NOT NULL DEFAULT '',
    digest text NOT NULL DEFAULT '',
    snapshot_id uuid,
    link_state text NOT NULL DEFAULT 'active' CHECK (link_state IN ('active', 'revoked')),
    revoked_at timestamptz,
    revocation_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id, knowledge_uri, source_id, location),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id),
    FOREIGN KEY (workspace_id, snapshot_id) REFERENCES source_snapshots (workspace_id, id) ON DELETE SET NULL (snapshot_id),
    CHECK ((link_state = 'revoked') = (revoked_at IS NOT NULL))
);
CREATE INDEX knowledge_source_links_source ON knowledge_source_links (workspace_id, source_id, location);

-- A release has a manifest only when every item's cited source was resolved to
-- a registered source. A release without one is legacy: its links are
-- incomplete, so a revocation cannot say which items it affects.
CREATE TABLE release_source_manifests (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('complete', 'backfilled')),
    items integer NOT NULL CHECK (items >= 0),
    links integer NOT NULL CHECK (links >= 0),
    built_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id)
);

-- Append-only audit of trust withdrawals. No source text, URL or token.
CREATE TABLE revocation_events (
    workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    source_id text NOT NULL,
    location text NOT NULL DEFAULT '',
    kind text NOT NULL CHECK (kind IN ('source-denied', 'permission-change', 'deleted', 'shareability-withdrawn', 'source-removed', 'operator')),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z0-9-]{2,48}$'),
    actor text NOT NULL CHECK (actor <> ''),
    release_id uuid,
    affected_items integer NOT NULL DEFAULT 0 CHECK (affected_items >= 0),
    links_complete boolean NOT NULL,
    held boolean NOT NULL DEFAULT false,
    retrieval_disabled boolean NOT NULL DEFAULT false,
    purged_snapshots integer NOT NULL DEFAULT 0 CHECK (purged_snapshots >= 0),
    generation_before bigint NOT NULL,
    generation_after bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
CREATE INDEX revocation_events_order ON revocation_events (workspace_id, seq);

CREATE FUNCTION revocation_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'revocation events are append-only' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER revocation_events_guard BEFORE UPDATE OR DELETE ON revocation_events
    FOR EACH ROW EXECUTE FUNCTION revocation_events_guard();

-- Drift candidates carry old and new digests and a safe change code. The
-- candidate itself is an ordinary KF-27 learning candidate of kind 'drift'.
CREATE TABLE learning_candidate_drift (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    candidate_id uuid NOT NULL,
    change_id uuid NOT NULL,
    source_id text NOT NULL,
    location text NOT NULL,
    change_kind text NOT NULL CHECK (change_kind IN ('upsert', 'delete', 'permission-change')),
    old_version text NOT NULL DEFAULT '',
    new_version text NOT NULL DEFAULT '',
    old_digest text NOT NULL DEFAULT '',
    new_digest text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT '' CHECK (detail ~ '^[a-z0-9-]{0,48}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, candidate_id, change_id),
    FOREIGN KEY (workspace_id, candidate_id) REFERENCES learning_candidates (workspace_id, id) ON DELETE CASCADE
);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['source_checkpoints', 'source_objects', 'source_changes', 'source_sync_runs', 'source_access_state',
        'knowledge_source_links', 'release_source_manifests', 'revocation_events', 'learning_candidate_drift']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;

-- The one permission decision. Serving, publication, evaluation and rollback
-- all ask this function, so they cannot disagree. A source may be shared when
--   * the operator configured it as workspace-shareable and the attestation, if
--     any, has not expired,
--   * the last permission check says allow and has not expired, and
--   * the object is not revoked, and is not a known deletion of a source that
--     withdraws on delete.
-- Unknown, absent and expired all mean no. Row-level security applies to the
-- caller, so another workspace's state is invisible. loc may be empty for a
-- source-level question.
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
$$;
