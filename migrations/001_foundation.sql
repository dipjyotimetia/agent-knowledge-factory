-- Foundation of the Agent Knowledge Factory schema: extensions, roles, the
-- operator capability, workspaces, the audit and read logs, and the erasure
-- ledger.
--
-- Git remains the source of truth for approved knowledge. These tables are
-- operational state, event history and a rebuildable search index.
--
-- Every tenant table is forced under row-level security keyed by the
-- transaction-local setting akf.workspace_id (see 008_row_level_security.sql). The
-- application sets that value from the authenticated principal, never from an
-- untrusted client id alone. There is intentionally no bypass flag: a role that
-- can set custom GUCs must still be told the workspace by the trusted HTTP or
-- CLI layer, and installer writes run on a separate superuser connection that
-- never serves API traffic.
--
-- Role grants live in Go (postgres.GrantAppRole), not here.
--
-- The schema is split by subsystem across 001 to 008, applied in name order.
-- Each file creates only objects whose dependencies an earlier file or an
-- earlier section of the same file created. Row-level security for every
-- tenant table is in 008_row_level_security.sql.

-- ===========================================================================
-- Extensions, roles and the operator capability
-- ===========================================================================

CREATE EXTENSION IF NOT EXISTS pg_trgm;
-- pgvector backs the ANN store (knowledge_ann_embeddings). Lexical search stays
-- the default; the real[] cache (knowledge_embeddings) needs no extension.
CREATE EXTENSION IF NOT EXISTS vector;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator') THEN
        CREATE ROLE akf_operator NOLOGIN NOSUPERUSER NOBYPASSRLS;
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'akf_operator was not created. Only a superuser can resume publication until it exists.';
END $$;

-- The operator capability is a database role, not a request field. The runtime
-- application role is never a member of akf_operator.
CREATE FUNCTION akf_is_operator() RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false)
        OR CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator')
                THEN pg_has_role(current_user, 'akf_operator', 'MEMBER') ELSE false END
$$;

-- ===========================================================================
-- Workspaces
-- ===========================================================================

-- publication_hold is the single stored publication flag. publication_mode is
-- derived from it so the two vocabularies can never disagree. A new workspace
-- starts held. The foreign keys to releases and receipts are added once those
-- tables exist (005_publication.sql).
CREATE TABLE workspaces (
    id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    knowledge_repo TEXT NOT NULL,
    knowledge_root TEXT NOT NULL DEFAULT '',
    published_sha TEXT NOT NULL DEFAULT '',
    security_policy JSONB NOT NULL DEFAULT '{}'::jsonb,
    curation_settings JSONB NOT NULL DEFAULT '{}'::jsonb,
    retention_days INTEGER NOT NULL DEFAULT 30 CHECK (retention_days >= 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    publication_generation bigint NOT NULL DEFAULT 0,
    active_release_id uuid,
    publication_hold boolean NOT NULL DEFAULT true,
    active_publication_receipt_id uuid,
    publication_mode text GENERATED ALWAYS AS (CASE WHEN publication_hold THEN 'held' ELSE 'normal' END) STORED,
    hold_reason_code text NOT NULL DEFAULT '',
    hold_actor text NOT NULL DEFAULT '',
    held_at timestamptz,
    last_safe_release_id uuid,
    retrieval_unavailable boolean NOT NULL DEFAULT false,
    -- A workspace-level legal hold. While it is set, every retention delete is
    -- suspended and erasure is refused. Only the operator role may change it.
    legal_hold boolean NOT NULL DEFAULT false,
    legal_hold_reason text NOT NULL DEFAULT '' CHECK (legal_hold_reason ~ '^([a-z][a-z0-9-]{2,47})?$'),
    legal_hold_actor text NOT NULL DEFAULT '' CHECK (length(legal_hold_actor) <= 128),
    legal_hold_at timestamptz,
    CONSTRAINT workspaces_id_format CHECK (
        char_length(id) BETWEEN 1 AND 64
        AND id ~ '^[a-z0-9]+(-[a-z0-9]+)*$'
    )
);

-- Only the operator capability may leave a hold. The runtime role may place a
-- workspace in a hold, never lift one.
CREATE FUNCTION workspaces_control_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.publication_hold AND NOT NEW.publication_hold AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'leaving a publication hold requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workspaces_control_guard BEFORE UPDATE OF publication_hold ON workspaces
    FOR EACH ROW EXECUTE FUNCTION workspaces_control_guard();

-- While a workspace is held, only the operator capability may move the active
-- release or re-enable retrieval. The runtime role may still place a hold,
-- bump the generation and disable retrieval. Promotion refuses a held
-- workspace in Go (ErrHeld); this trigger refuses it in the database too.
-- workspaces_control_guard above covers leaving the hold itself.
--
-- published_sha alone is not guarded: a published read serves only when
-- (active_release_id, published_sha) names a recorded release, so changing it
-- without active_release_id cannot select another release, only fail closed.
-- Local index fixtures (index.NewFixture, tests only) write it directly on a
-- new workspace, which starts held.
CREATE FUNCTION workspaces_held_pointer_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.publication_hold AND NOT akf_is_operator() AND (
        (OLD.active_release_id, OLD.active_publication_receipt_id, OLD.last_safe_release_id)
            IS DISTINCT FROM (NEW.active_release_id, NEW.active_publication_receipt_id, NEW.last_safe_release_id)
        OR (OLD.retrieval_unavailable AND NOT NEW.retrieval_unavailable)
    ) THEN
        RAISE EXCEPTION 'moving the active release of a held workspace requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workspaces_held_pointer_guard
    BEFORE UPDATE OF active_release_id, active_publication_receipt_id, last_safe_release_id, retrieval_unavailable ON workspaces
    FOR EACH ROW EXECUTE FUNCTION workspaces_held_pointer_guard();

CREATE FUNCTION workspaces_legal_hold_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.legal_hold, OLD.legal_hold_reason, OLD.legal_hold_actor, OLD.legal_hold_at)
        IS DISTINCT FROM (NEW.legal_hold, NEW.legal_hold_reason, NEW.legal_hold_actor, NEW.legal_hold_at)
        AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'changing a legal hold requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workspaces_legal_hold_guard BEFORE UPDATE OF legal_hold, legal_hold_reason, legal_hold_actor, legal_hold_at ON workspaces
    FOR EACH ROW EXECUTE FUNCTION workspaces_legal_hold_guard();

-- ===========================================================================
-- Audit log and read log
-- ===========================================================================

-- Hash-chained audit (internal/audit). Every row is hash version 2 and names
-- its HMAC key id, or '' for unkeyed SHA-256.
CREATE TABLE audit_events (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    actor TEXT NOT NULL,
    request_id TEXT NOT NULL,
    action TEXT NOT NULL,
    object_type TEXT NOT NULL,
    object_id TEXT NOT NULL,
    object_revision TEXT NOT NULL DEFAULT '',
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    prev_hash TEXT NOT NULL DEFAULT '',
    event_hash TEXT NOT NULL DEFAULT '',
    chain_seq BIGINT NOT NULL DEFAULT 0,
    hash_version smallint NOT NULL DEFAULT 2,
    hash_key_id text NOT NULL DEFAULT '',
    CONSTRAINT audit_events_hash_version_check CHECK (hash_version = 2),
    CONSTRAINT audit_events_hash_key_check CHECK (
        hash_key_id = '' OR hash_key_id ~ '^[a-z0-9][a-z0-9._-]{0,31}$'),
    -- One row per position in a workspace's chain. The index also serves the
    -- tail read in audit.Append.
    CONSTRAINT audit_events_chain_seq_key UNIQUE (workspace_id, chain_seq)
);
CREATE INDEX audit_events_workspace_idx ON audit_events (workspace_id, created_at);

-- The audit log is append-only. GrantAppRole withholds UPDATE and DELETE from
-- the runtime role; this trigger refuses UPDATE for every role, and DELETE for
-- every role but a superuser tearing down a whole workspace (the foreign key to
-- workspaces does not cascade).
CREATE FUNCTION audit_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'audit records are immutable' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER audit_events_guard BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION audit_events_guard();

-- Redacted query log. Each read is attributed to the authenticated actor and
-- records the returned item URIs (bounded), never item text.
CREATE TABLE query_logs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    query_redacted TEXT NOT NULL,
    result_count INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    operation text NOT NULL DEFAULT 'search' CHECK (operation IN ('search', 'get', 'context', 'list')),
    actor text NOT NULL DEFAULT '' CHECK (length(actor) <= 256),
    actor_role text NOT NULL DEFAULT '' CHECK (length(actor_role) <= 32),
    client text NOT NULL DEFAULT '' CHECK (length(client) <= 32),
    item_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(item_uris) <= 64)
);
CREATE INDEX query_logs_by_time ON query_logs (workspace_id, created_at);

-- Read attribution is never rewritten: the trigger refuses UPDATE for every
-- role, and GrantAppRole withholds UPDATE from the runtime role. Retention and
-- erasure remove whole rows with DELETE.
CREATE FUNCTION query_logs_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'query log records are immutable' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER query_logs_guard BEFORE UPDATE ON query_logs
    FOR EACH ROW EXECUTE FUNCTION query_logs_guard();

-- ===========================================================================
-- Retention: the erasure ledger
-- ===========================================================================

-- The ledger of operator erasures. It stores a salted digest of the target and
-- the row keys an erasure removed, never the value, so the ledger can be
-- exported and re-applied after a backup restore.
CREATE TABLE erasure_requests (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('source-object', 'term')),
    -- sha256(salt || kind || 0x00 || value), hex. The salt is per row, so the
    -- same value erased twice does not produce the same digest.
    target_salt text NOT NULL CHECK (target_salt ~ '^[a-f0-9]{32}$'),
    target_digest text NOT NULL CHECK (target_digest ~ '^[a-f0-9]{64}$'),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    actor text NOT NULL CHECK (length(actor) BETWEEN 1 AND 128),
    -- Row keys the erasure removed or scrubbed, by table. Ids and digests only.
    targets jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(targets) = 'object' AND pg_column_size(targets) <= 4194304),
    -- Counts by table, and the knowledge items that still quote the target.
    counts jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(counts) = 'object'),
    created_at timestamptz NOT NULL DEFAULT now(),
    reapplied_at timestamptz,
    PRIMARY KEY (workspace_id, id)
);

-- Only the operator role writes the ledger. A row is never deleted, and only
-- reapplied_at may change, so the record of what was erased survives.
CREATE FUNCTION erasure_requests_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'erasure requests are retained' USING ERRCODE = '42501';
    END IF;
    IF NOT akf_is_operator() THEN
        RAISE EXCEPTION 'erasure requests require the operator role' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'UPDATE' AND (OLD.workspace_id, OLD.id, OLD.kind, OLD.target_salt, OLD.target_digest, OLD.reason_code, OLD.actor, OLD.targets, OLD.counts, OLD.created_at)
        IS DISTINCT FROM (NEW.workspace_id, NEW.id, NEW.kind, NEW.target_salt, NEW.target_digest, NEW.reason_code, NEW.actor, NEW.targets, NEW.counts, NEW.created_at) THEN
        RAISE EXCEPTION 'an erasure request is immutable' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER erasure_requests_guard BEFORE INSERT OR UPDATE OR DELETE ON erasure_requests
    FOR EACH ROW EXECUTE FUNCTION erasure_requests_guard();

-- ===========================================================================
-- Batch jobs
-- ===========================================================================

-- Lease-fenced batch jobs (ADR 0027). The worker runs re-embedding, the
-- curation drain, retention, learning discovery and source sync from this
-- table instead of Temporal schedules. One row per workspace and job kind.
-- A worker claims a due row by setting a new lease token and lease_until;
-- only the holder of that token may extend the lease or finish the run, so
-- two workers never run the same job at once. A crashed holder's lease
-- expires and the next worker takes the row over.
CREATE TABLE scheduled_jobs (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    kind text NOT NULL CHECK (kind IN ('reembed', 'curation', 'retention', 'discovery', 'sources')),
    every_seconds integer NOT NULL CHECK (every_seconds BETWEEN 1 AND 31536000),
    next_run_at timestamptz NOT NULL DEFAULT now(),
    lease_token uuid,
    lease_until timestamptz,
    last_started_at timestamptz,
    last_finished_at timestamptz,
    last_outcome text NOT NULL DEFAULT '' CHECK (last_outcome IN ('', 'succeeded', 'failed')),
    runs bigint NOT NULL DEFAULT 0 CHECK (runs >= 0),
    PRIMARY KEY (workspace_id, kind),
    CHECK ((lease_token IS NULL) = (lease_until IS NULL))
);
