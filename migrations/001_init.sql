-- Schema of the Agent Knowledge Factory.
--
-- Git remains the source of truth for approved knowledge. These tables are
-- metadata, event history and a rebuildable search index.
--
-- Every tenant table is forced under row-level security keyed by the
-- transaction-local setting akf.workspace_id (see the end of this file). The
-- application sets that value from the authenticated principal, never from an
-- untrusted client id alone. There is intentionally no bypass flag: a role that
-- can set custom GUCs must still be told the workspace by the trusted HTTP or
-- CLI layer, and installer writes run on a separate superuser connection that
-- never serves API traffic.
--
-- Role grants are not here. They live in GrantAppRole
-- (internal/storage/postgres/db.go).
--
-- Sections:
--   1. Extensions, roles and shared functions
--   2. Workspaces, sources and knowledge
--   3. Gaps, proposals, evaluation, audit and feedback
--   4. Publication, releases and investigations
--   5. Publication control (KF-25)
--   6. Experience ingestion (KF-26)
--   7. Learning candidates (KF-27)
--   8. Agentic curator (KF-28)
--   9. Feedback classification (KF-29)
--  10. Source connectors and access (KF-31)
--  11. Procedure mining (KF-30)
--  12. Knowledge lifecycle (KF-33)
--  13. Retrieval sections and embeddings (KF-34)
--  14. Execution replay (KF-35)
--  15. Learning metrics indexes (KF-36)
--  16. Audit integrity, retention and erasure
--  17. Release notifications
--  18. Row-level security

-- ===========================================================================
-- 1. Extensions, roles and shared functions
-- ===========================================================================

CREATE EXTENSION IF NOT EXISTS pg_trgm;
-- pgvector backs the HNSW index for dimension 1536 (ADR 0011, ADR 0022).
CREATE EXTENSION IF NOT EXISTS vector;

-- The operator capability is a database role, not a request field. The runtime
-- application role is never a member of akf_operator.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator') THEN
        CREATE ROLE akf_operator NOLOGIN NOSUPERUSER NOBYPASSRLS;
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'akf_operator was not created. Only a superuser can resume publication until it exists.';
END $$;

CREATE FUNCTION akf_is_operator() RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false)
        OR CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator')
                THEN pg_has_role(current_user, 'akf_operator', 'MEMBER') ELSE false END
$$;

-- Shape of source ACL tags. Empty tags are valid and never hide an object.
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

-- The digest an item's text is withdrawn and remediated by. It covers the text
-- an agent can read, so a remediation that changes the guidance is visible and
-- a rewritten metadata block alone is not.
CREATE FUNCTION knowledge_content_digest(title text, description text, body text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
    SELECT encode(sha256(convert_to(coalesce(title, '') || E'\n' || coalesce(description, '') || E'\n' || coalesce(body, ''), 'UTF8')), 'hex')
$$;

-- Whether an item may be served, from its stored lifecycle block. It is a pure
-- function of the stored metadata and the clock the caller passes, so every read
-- path asks the same question. No block is a legacy item and is served. A block
-- it cannot read, a scope narrower than the workspace, an interval that has not
-- started or has ended all deny. The serve window is computed when the release
-- is indexed, from the item's validity, review date and the stale policy.
CREATE FUNCTION knowledge_lifecycle_ok(meta jsonb, at timestamptz) RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
DECLARE
    block jsonb := meta -> 'lifecycle';
    lo timestamptz;
    hi timestamptz;
BEGIN
    IF block IS NULL THEN
        RETURN true;
    END IF;
    IF jsonb_typeof(block) <> 'object' THEN
        RETURN false;
    END IF;
    IF coalesce(block ->> 'scope', 'workspace') <> 'workspace' THEN
        RETURN false;
    END IF;
    IF block ->> 'serve_from' IS NOT NULL THEN
        lo := (block ->> 'serve_from')::timestamptz;
        IF at < lo THEN
            RETURN false;
        END IF;
    END IF;
    IF block ->> 'serve_until' IS NOT NULL THEN
        hi := (block ->> 'serve_until')::timestamptz;
        IF at >= hi THEN
            RETURN false;
        END IF;
    END IF;
    RETURN true;
EXCEPTION WHEN others THEN
    RETURN false;
END $$;

-- ===========================================================================
-- 2. Workspaces, sources and knowledge
-- ===========================================================================

-- publication_hold is the single stored flag. publication_mode is derived from
-- it so readers of either can never disagree. The foreign keys to releases and
-- receipts are added in section 4, after those tables.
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
    -- While legal_hold is set, every retention delete is suspended and erasure
    -- is refused. Only the operator role may set or clear it.
    legal_hold boolean NOT NULL DEFAULT false,
    legal_hold_reason text NOT NULL DEFAULT '' CHECK (legal_hold_reason ~ '^([a-z][a-z0-9-]{2,47})?$'),
    legal_hold_actor text NOT NULL DEFAULT '' CHECK (length(legal_hold_actor) <= 128),
    legal_hold_at timestamptz,
    CONSTRAINT workspaces_id_format CHECK (
        char_length(id) BETWEEN 1 AND 64
        AND id ~ '^[a-z0-9]+(-[a-z0-9]+)*$'
    )
);

-- Only the operator capability may leave a hold or write control state. The
-- runtime role may place a workspace in a hold, never lift one.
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

-- A credential is always a reference such as env:NAME, never the secret.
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
    -- acl: mapped. A tagged object is hidden from a caller with no tags.
    acl_enforced boolean NOT NULL DEFAULT false,
    webhook_secret_ref text NOT NULL DEFAULT ''
        CHECK (webhook_secret_ref = '' OR webhook_secret_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$'),
    -- acl: workspace-open. The explicit opt-out that shows a tagged object to a
    -- caller with no tags (ADR 0014).
    acl_untagged_open boolean NOT NULL DEFAULT false,
    CONSTRAINT source_connections_credential_ref_not_secret CHECK (credential_ref !~ '-----BEGIN'),
    CONSTRAINT source_connections_workspace_id_unique UNIQUE (workspace_id, id),
    CONSTRAINT source_connections_source_unique UNIQUE (workspace_id, source_id),
    CONSTRAINT source_connections_credential_ref_form
        CHECK (credential_ref = '' OR credential_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$'),
    CONSTRAINT source_connections_acl_mode CHECK (NOT (acl_enforced AND acl_untagged_open))
);

-- Identity is (workspace, connection, location, version), so two connections
-- that expose the same path cannot overwrite each other. A snapshot is not
-- authority until a fetch proves it (identity_state = 'proven').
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
    identity_state text NOT NULL DEFAULT 'legacy' CHECK (identity_state IN ('legacy', 'proven')),
    original_digest text NOT NULL DEFAULT '',
    permission_status text NOT NULL DEFAULT 'unknown' CHECK (permission_status IN ('granted', 'denied', 'unknown')),
    permission_proof text NOT NULL DEFAULT 'none' CHECK (permission_proof IN ('provider', 'attestation', 'none')),
    provider_metadata jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(provider_metadata) = 'object' AND pg_column_size(provider_metadata) <= 4096),
    fetched_at timestamptz,
    batch_id uuid,
    purged_at timestamptz,
    purge_reason text NOT NULL DEFAULT '' CHECK (purge_reason ~ '^[a-z0-9-]{0,48}$'),
    CONSTRAINT source_snapshots_workspace_id_unique UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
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

-- Three knowledge types. data-access says where to query a source, without a
-- copy of its rows. last_reviewed_at is derived from human verification events
-- in Git, never from the time an item was indexed.
CREATE TABLE knowledge_items (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    uri TEXT NOT NULL,
    item_type TEXT NOT NULL CHECK (item_type IN ('concept', 'skill', 'data-access')),
    concept_type TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL,
    git_sha TEXT NOT NULL,
    path TEXT NOT NULL,
    status TEXT NOT NULL,
    trust_tier TEXT NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    approved BOOLEAN NOT NULL DEFAULT FALSE,
    superseded_by TEXT,
    stale BOOLEAN NOT NULL DEFAULT FALSE,
    warnings JSONB NOT NULL DEFAULT '[]'::jsonb,
    headings TEXT NOT NULL DEFAULT '',
    search_vector tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(title, '')), 'A')
        || setweight(to_tsvector('english', coalesce(description, '')), 'B')
        || setweight(to_tsvector('english', coalesce(headings, '')), 'B')
        || setweight(to_tsvector('english', coalesce(body, '')), 'D')
    ) STORED,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_reviewed_at TIMESTAMPTZ,
    UNIQUE (workspace_id, uri, git_sha),
    -- A workspace-composite key so a section can only reference an item of its
    -- own workspace.
    CONSTRAINT knowledge_items_workspace_id_key UNIQUE (workspace_id, id)
);

CREATE INDEX knowledge_items_fts_idx ON knowledge_items USING GIN (search_vector);
CREATE INDEX knowledge_items_title_trgm_idx ON knowledge_items USING GIN (title gin_trgm_ops);
CREATE INDEX knowledge_items_body_trgm_idx ON knowledge_items USING GIN (body gin_trgm_ops);
CREATE INDEX knowledge_items_workspace_sha_idx ON knowledge_items (workspace_id, git_sha);

-- Derived and rebuildable. Search reads this table, filtered to the workspace
-- published SHA, so a rebuild can swap the index without treating Git history
-- as lost.
CREATE TABLE knowledge_search_index (
    knowledge_item_id UUID PRIMARY KEY REFERENCES knowledge_items (id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    document tsvector NOT NULL,
    approved BOOLEAN NOT NULL,
    git_sha TEXT NOT NULL,
    status TEXT NOT NULL,
    superseded_by TEXT
);

CREATE INDEX knowledge_search_index_fts_idx ON knowledge_search_index USING GIN (document);
CREATE INDEX knowledge_search_index_scope_idx ON knowledge_search_index (workspace_id, git_sha, approved);

-- trace_ref is never stored here as an opaque value. A run with no reported
-- outcome is unknown, never success.
CREATE TABLE agent_runs (
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    id TEXT NOT NULL,
    task_kind TEXT NOT NULL,
    trace_ref TEXT,
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    outcome text NOT NULL DEFAULT 'unknown'
        CHECK (outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    outcome_source text NOT NULL DEFAULT 'none'
        CHECK (outcome_source IN ('none', 'agent_reported', 'independent_check')),
    PRIMARY KEY (workspace_id, id)
);

-- ===========================================================================
-- 3. Gaps, proposals, evaluation, audit and feedback
-- ===========================================================================

CREATE TABLE gap_reports (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    agent_id TEXT NOT NULL,
    agent_run_id TEXT,
    task_kind TEXT NOT NULL,
    category TEXT NOT NULL,
    summary TEXT NOT NULL,
    observed TEXT NOT NULL,
    expected TEXT NOT NULL,
    knowledge_refs TEXT[] NOT NULL DEFAULT '{}',
    evidence_refs TEXT[] NOT NULL DEFAULT '{}',
    trace_ref TEXT,
    client_event_id TEXT NOT NULL,
    reported_severity TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    dedupe_signature TEXT NOT NULL,
    failure_signature TEXT NOT NULL,
    canonical_gap_id UUID REFERENCES gap_reports (id),
    source_revision TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- How a verified gap was proven. legacy-unverified is kept for data
    -- recorded before release proof existed; it is never written now.
    proof_kind text CHECK (proof_kind IN ('legacy-unverified', 'retrieval', 'execution')),
    trace_actor text,
    trace_curator boolean NOT NULL DEFAULT false,
    recurrence_of uuid,
    UNIQUE (workspace_id, agent_id, client_event_id),
    CONSTRAINT gap_reports_state_chk CHECK (state IN (
        'new', 'triaged', 'investigating', 'proposal-ready', 'awaiting-review',
        'accepted', 'rejected', 'published', 'verified',
        'duplicate', 'insufficient-evidence', 'cancelled', 'failed'
    )),
    CONSTRAINT gap_reports_workspace_id_unique UNIQUE (workspace_id, id),
    -- A trace reference is a server-issued trace record bound to its actor and run.
    CONSTRAINT gap_trace_authority CHECK (
        (trace_ref IS NULL AND trace_actor IS NULL AND NOT trace_curator)
        OR (trace_ref IS NOT NULL AND trace_ref ~ '^trace:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND trace_actor IS NOT NULL AND trace_actor <> '' AND agent_run_id IS NOT NULL AND agent_run_id <> '')
    ),
    FOREIGN KEY (workspace_id, recurrence_of) REFERENCES gap_reports (workspace_id, id)
);

-- One open investigation per failure signature inside a workspace.
-- Duplicate submissions point at the canonical row and are excluded here.
CREATE UNIQUE INDEX gap_reports_one_open_dedupe
    ON gap_reports (workspace_id, dedupe_signature)
    WHERE canonical_gap_id IS NULL
      AND state IN (
          'new', 'triaged', 'investigating', 'proposal-ready',
          'awaiting-review', 'accepted', 'published'
      );

CREATE INDEX gap_reports_workspace_state_idx ON gap_reports (workspace_id, state);

CREATE TABLE gap_events (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_id UUID NOT NULL REFERENCES gap_reports (id),
    from_state TEXT,
    to_state TEXT NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    correlation_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX gap_events_gap_idx ON gap_events (workspace_id, gap_id, created_at);

CREATE TABLE evidence_links (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_id UUID NOT NULL REFERENCES gap_reports (id),
    snapshot_id UUID REFERENCES source_snapshots (id),
    location TEXT NOT NULL,
    revision TEXT NOT NULL,
    digest TEXT NOT NULL DEFAULT '',
    classification TEXT NOT NULL,
    verification_state TEXT NOT NULL,
    excerpt TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT evidence_links_verification_chk CHECK (verification_state IN (
        'unverified', 'verified', 'rejected', 'forged'
    ))
);

CREATE TABLE proposals (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_ids UUID[] NOT NULL,
    source_revisions JSONB NOT NULL DEFAULT '[]'::jsonb,
    target_paths TEXT[] NOT NULL DEFAULT '{}',
    diff TEXT NOT NULL DEFAULT '',
    edits JSONB NOT NULL DEFAULT '[]'::jsonb,
    claim_evidence_map JSONB NOT NULL DEFAULT '[]'::jsonb,
    conflicts JSONB NOT NULL DEFAULT '[]'::jsonb,
    risk_level TEXT NOT NULL,
    validation_results JSONB NOT NULL DEFAULT '[]'::jsonb,
    evaluation_results JSONB NOT NULL DEFAULT '{}'::jsonb,
    git_pr_url TEXT NOT NULL DEFAULT '',
    git_branch TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    approval_status TEXT NOT NULL,
    decision TEXT NOT NULL,
    model_name TEXT NOT NULL DEFAULT '',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    git_pr_number INTEGER NOT NULL DEFAULT 0,
    forge_repository text,
    forge_installation text,
    forge_base_branch text,
    forge_base_sha text,
    CONSTRAINT proposals_approval_chk CHECK (approval_status IN (
        'draft', 'open', 'changes-requested', 'approved', 'rejected', 'merged'
    )),
    CONSTRAINT proposals_decision_chk CHECK (decision IN (
        'update', 'create-skill', 'no-change', 'escalate', 'insufficient-evidence'
    )),
    CONSTRAINT proposals_workspace_id_unique UNIQUE (workspace_id, id)
);
CREATE UNIQUE INDEX proposal_forge_pr ON proposals (workspace_id, forge_repository, git_pr_number)
    WHERE forge_repository IS NOT NULL AND git_pr_number IS NOT NULL;

CREATE TABLE validation_runs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    proposal_id UUID NOT NULL REFERENCES proposals (id),
    check_name TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('pass', 'fail')),
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE evaluation_cases (
    id TEXT NOT NULL,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    name TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('documentation-gap', 'contradiction', 'negative')),
    task_prompt TEXT NOT NULL,
    retrieval_query TEXT NOT NULL DEFAULT '',
    gold JSONB NOT NULL,
    critical BOOLEAN NOT NULL DEFAULT FALSE,
    expects_change BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (workspace_id, id)
);

-- before and after score a proposal. update and publish record the gate on a
-- knowledge update and on a publish.
CREATE TABLE evaluation_runs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    proposal_id UUID REFERENCES proposals (id),
    phase TEXT NOT NULL CHECK (phase IN ('before', 'after', 'update', 'publish')),
    knowledge_sha TEXT NOT NULL,
    passed INTEGER NOT NULL,
    failed INTEGER NOT NULL,
    critical_regressions INTEGER NOT NULL,
    results JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Hash-chained and append-only (see section 16 for the guard). Version 2
-- hashes name their HMAC key id, or '' for unkeyed SHA-256. Version 1 is kept
-- so a version 1 row still verifies under its own rules.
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
    hash_version smallint NOT NULL DEFAULT 1,
    hash_key_id text NOT NULL DEFAULT '',
    CONSTRAINT audit_events_hash_version_check CHECK (hash_version IN (1, 2)),
    CONSTRAINT audit_events_hash_key_check CHECK (
        hash_key_id = '' OR (hash_version = 2 AND hash_key_id ~ '^[a-z0-9][a-z0-9._-]{0,31}$'))
);

CREATE INDEX audit_events_workspace_idx ON audit_events (workspace_id, created_at);

-- Feedback is an observation: never evidence, never a credential and never a
-- source of authority. Its classification lives in feedback_classifications.
-- consumed_at and legacy are KF-17 metadata that nothing writes now.
CREATE TABLE feedback (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    knowledge_uri TEXT NOT NULL,
    revision TEXT NOT NULL,
    observation TEXT NOT NULL,
    agent_run_id TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    consumed_at TIMESTAMPTZ,
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version = 1),
    -- Assigned by the server from the authenticated principal. A request field
    -- never sets them. 'unknown' means the owner could not be verified.
    actor_id text NOT NULL DEFAULT 'unknown'
        CHECK (actor_id = 'unknown' OR actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    actor_role text NOT NULL DEFAULT 'unknown'
        CHECK (actor_role IN ('agent', 'curator', 'reviewer', 'operator', 'system', 'unknown')),
    channel text NOT NULL DEFAULT 'legacy'
        CHECK (channel IN ('mcp', 'http', 'experience', 'pr-diff', 'reviewer', 'legacy')),
    -- Client idempotency key, the experience event ID, or a server-assigned value.
    source_event_id text NOT NULL,
    observation_digest text NOT NULL,
    -- clean, or injection-suspected: stored for a reviewer, never offered to a
    -- model, the curator or Git.
    screen text NOT NULL DEFAULT 'clean' CHECK (screen IN ('clean', 'injection-suspected')),
    -- Client hints. They are untrusted and can only narrow scope.
    hint_kind text CHECK (hint_kind IS NULL OR length(hint_kind) <= 40),
    hint_scope text CHECK (hint_scope IS NULL OR length(hint_scope) <= 40),
    hint_scope_id text CHECK (hint_scope_id IS NULL OR length(hint_scope_id) <= 128),
    hint_valid_until timestamptz,
    -- Content expires with the workspace retention. The row stays as a
    -- content-free receipt: ids, digest and timestamps.
    expires_at timestamptz,
    content_removed_at timestamptz,
    legacy boolean NOT NULL DEFAULT false,
    CONSTRAINT feedback_workspace_id_unique UNIQUE (workspace_id, id),
    CONSTRAINT feedback_observation_digest_chk CHECK (observation_digest ~ '^[a-f0-9]{64}$'),
    CONSTRAINT feedback_source_event_chk CHECK (length(source_event_id) BETWEEN 1 AND 200),
    CONSTRAINT feedback_observation_size_chk CHECK (octet_length(observation) <= 4096)
);
-- One delivery per actor and channel and key. A reused key with a different
-- digest is a conflict decided by the application.
CREATE UNIQUE INDEX feedback_idempotency ON feedback (workspace_id, channel, actor_id, source_event_id);
CREATE INDEX feedback_relevance ON feedback (workspace_id, knowledge_uri, revision, created_at, id);
CREATE INDEX feedback_run ON feedback (workspace_id, agent_run_id) WHERE agent_run_id IS NOT NULL;
CREATE INDEX feedback_expiry ON feedback (workspace_id, expires_at) WHERE content_removed_at IS NULL;

-- Only the observation text may change, and only to be removed under retention.
CREATE FUNCTION feedback_immutable_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- expires_at is the retention deadline, an operational setting and not part
    -- of the observation. The runtime role cannot write it: it has no UPDATE grant.
    IF (to_jsonb(NEW) - 'observation' - 'content_removed_at' - 'consumed_at' - 'expires_at')
       IS DISTINCT FROM (to_jsonb(OLD) - 'observation' - 'content_removed_at' - 'consumed_at' - 'expires_at') THEN
        RAISE EXCEPTION 'feedback observations are immutable' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.observation IS DISTINCT FROM OLD.observation
       AND NOT (NEW.observation = '' AND NEW.content_removed_at IS NOT NULL AND OLD.content_removed_at IS NULL) THEN
        RAISE EXCEPTION 'feedback text can only be removed by retention' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.content_removed_at IS NOT NULL AND NEW.content_removed_at IS DISTINCT FROM OLD.content_removed_at THEN
        RAISE EXCEPTION 'feedback content removal is final' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER feedback_immutable BEFORE UPDATE ON feedback
    FOR EACH ROW EXECUTE FUNCTION feedback_immutable_guard();

-- Webhook replay is keyed on the signed payload, not only the unsigned delivery id.
CREATE TABLE webhook_deliveries (
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    delivery_id TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    event text,
    payload_digest text,
    PRIMARY KEY (workspace_id, delivery_id)
);
CREATE UNIQUE INDEX webhook_deliveries_payload_once
  ON webhook_deliveries (workspace_id, event, payload_digest) WHERE payload_digest IS NOT NULL;

-- Redacted query logs. Each read is attributed to the authenticated actor and
-- records the returned item URIs (bounded), never item text.
CREATE TABLE query_logs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    query_redacted TEXT NOT NULL,
    result_count INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    operation text NOT NULL DEFAULT 'search' CHECK (operation IN ('search', 'get', 'context')),
    actor text NOT NULL DEFAULT '' CHECK (length(actor) <= 256),
    actor_role text NOT NULL DEFAULT '' CHECK (length(actor_role) <= 32),
    client text NOT NULL DEFAULT '' CHECK (length(client) <= 32),
    item_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(item_uris) <= 64)
);

-- ===========================================================================
-- 4. Publication, releases and investigations
-- ===========================================================================

CREATE TABLE publication_operations (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    trigger text NOT NULL CHECK (trigger IN ('push', 'pr-merge', 'pr-head', 'reconcile', 'bootstrap', 'operator', 'resume')),
    repository text NOT NULL,
    branch text NOT NULL,
    installation text NOT NULL DEFAULT '',
    observed_sha text NOT NULL DEFAULT '',
    proposal_id uuid,
    delivery_id text,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','validating','staged','rejected','promoted','superseded','held')),
    lease_token bigint NOT NULL DEFAULT 0,
    lease_until timestamptz,
    available_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    -- How many times the operation has been claimed. Transient failures back
    -- off and stop after the configured maximum.
    attempts integer NOT NULL DEFAULT 0,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, delivery_id),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id),
    FOREIGN KEY (workspace_id, delivery_id) REFERENCES webhook_deliveries(workspace_id, delivery_id)
);
CREATE INDEX publication_pending ON publication_operations(workspace_id, available_at)
    WHERE state IN ('queued', 'validating', 'staged');
CREATE UNIQUE INDEX publication_periodic_pending ON publication_operations(workspace_id)
    WHERE trigger = 'reconcile' AND state IN ('queued', 'validating', 'staged');
CREATE INDEX publication_operations_finished ON publication_operations (workspace_id, created_at)
    WHERE state IN ('rejected', 'promoted', 'superseded');

CREATE TABLE publication_candidates (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    operation_id uuid,
    tree_digest text NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT now() + interval '1 day',
    PRIMARY KEY (workspace_id,id),
    FOREIGN KEY (workspace_id,operation_id) REFERENCES publication_operations(workspace_id,id)
);

CREATE TABLE publication_receipts (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    candidate_id uuid NOT NULL,
    operation_id uuid,
    proposal_id uuid,
    lease_token bigint NOT NULL,
    baseline_sha text NOT NULL,
    generation bigint NOT NULL,
    git_sha text NOT NULL,
    tree_digest text NOT NULL,
    policy_digest text NOT NULL,
    dataset_digest text NOT NULL,
    evaluator_digest text NOT NULL,
    outcome text NOT NULL CHECK (outcome IN ('passed','rejected')),
    reason text NOT NULL,
    results jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, operation_id) REFERENCES publication_operations(workspace_id, id),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id)
);

-- pruned_at marks a release whose staged index rows were deleted by retention.
-- A pruned release is refused as a rollback or replay target. The release row,
-- its receipt and its control history are kept.
CREATE TABLE knowledge_releases (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    repository text NOT NULL,
    git_sha text NOT NULL,
    tree_digest text NOT NULL,
    policy_digest text NOT NULL,
    dataset_digest text NOT NULL,
    receipt_id uuid NOT NULL,
    installed_at timestamptz NOT NULL DEFAULT now(),
    pruned_at timestamptz,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, repository, git_sha, tree_digest, policy_digest, dataset_digest),
    FOREIGN KEY (workspace_id, receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id)
);

ALTER TABLE workspaces ADD FOREIGN KEY (id, active_release_id) REFERENCES knowledge_releases(workspace_id, id);
ALTER TABLE workspaces ADD FOREIGN KEY (id, active_publication_receipt_id)
    REFERENCES publication_receipts(workspace_id, candidate_id);
ALTER TABLE workspaces ADD FOREIGN KEY (id, last_safe_release_id) REFERENCES knowledge_releases(workspace_id, id);

CREATE TABLE proposal_merge_links (
    workspace_id text NOT NULL,
    proposal_id uuid NOT NULL,
    pr_number integer NOT NULL,
    merge_sha text NOT NULL,
    release_id uuid NOT NULL,
    head_sha text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, proposal_id, pr_number, merge_sha),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id)
);

CREATE TABLE gap_retrieval_cases (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    case_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, gap_id, case_id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id)
);

CREATE TABLE investigation_attempts (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    gap_id uuid NOT NULL,
    base_release_id uuid,
    policy_version text NOT NULL,
    state text NOT NULL CHECK (state IN ('queued','running','review','parked','completed','failed','cancelled')),
    started_at timestamptz,
    review_at timestamptz,
    reminded_at timestamptz,
    evidence_ready boolean NOT NULL DEFAULT false,
    feedback_ready boolean NOT NULL DEFAULT false,
    legacy_review boolean NOT NULL DEFAULT false,
    proposal_id uuid,
    evaluation_receipt_id uuid,
    target_case_ids text[] NOT NULL DEFAULT '{}',
    result text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    trace_outcome text CHECK (trace_outcome IN ('used', 'unavailable')),
    PRIMARY KEY (workspace_id,id),
    FOREIGN KEY (workspace_id,gap_id) REFERENCES gap_reports(workspace_id,id),
    FOREIGN KEY (workspace_id,base_release_id) REFERENCES knowledge_releases(workspace_id,id),
    FOREIGN KEY (workspace_id,proposal_id) REFERENCES proposals(workspace_id,id),
    FOREIGN KEY (workspace_id,evaluation_receipt_id) REFERENCES publication_receipts(workspace_id,candidate_id)
);
CREATE UNIQUE INDEX investigation_one_live ON investigation_attempts(workspace_id,gap_id)
    WHERE state IN ('queued','running','review','parked');
CREATE INDEX investigation_queue ON investigation_attempts(workspace_id,state,created_at,id);

CREATE TABLE operation_ledger (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    kind text NOT NULL CHECK (kind IN ('prepare','open','model','pr')),
    operation_key text NOT NULL,
    request_digest text NOT NULL,
    status text NOT NULL CHECK (status IN ('pending','completed','failed')),
    attempt_count int NOT NULL DEFAULT 0 CHECK (attempt_count>=0),
    lease_token bigint NOT NULL DEFAULT 0,
    lease_until timestamptz,
    external_ref text NOT NULL DEFAULT '',
    error_code text NOT NULL DEFAULT '',
    result jsonb,
    PRIMARY KEY (workspace_id,attempt_id,kind,operation_key),
    FOREIGN KEY (workspace_id,attempt_id) REFERENCES investigation_attempts(workspace_id,id)
);

CREATE TABLE attempt_evidence (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    evidence_id text NOT NULL,
    snapshot_id uuid NOT NULL,
    digest text NOT NULL,
    PRIMARY KEY (workspace_id,attempt_id,evidence_id),
    FOREIGN KEY (workspace_id,attempt_id) REFERENCES investigation_attempts(workspace_id,id),
    FOREIGN KEY (workspace_id,snapshot_id) REFERENCES source_snapshots(workspace_id,id)
);

-- Two attempts may select the same observation. Links in
-- proposal_feedback_links, not a unique key, decide whether a proposal may use it.
CREATE TABLE attempt_feedback (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    feedback_id uuid NOT NULL,
    PRIMARY KEY (workspace_id,attempt_id,feedback_id),
    FOREIGN KEY (workspace_id,attempt_id) REFERENCES investigation_attempts(workspace_id,id),
    FOREIGN KEY (workspace_id,feedback_id) REFERENCES feedback(workspace_id,id)
);

CREATE TABLE trace_records (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    owner_actor text NOT NULL CHECK (owner_actor ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    agent_run_id text NOT NULL CHECK (length(agent_run_id) BETWEEN 1 AND 200),
    schema_version integer NOT NULL CHECK (schema_version = 1),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    sanitised_payload jsonb NOT NULL CHECK (jsonb_typeof(sanitised_payload) = 'object'),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at >= created_at),
    status text NOT NULL DEFAULT 'ready' CHECK (status = 'ready'),
    PRIMARY KEY (workspace_id, id)
);
CREATE INDEX trace_records_expiry ON trace_records(workspace_id, expires_at);

-- ===========================================================================
-- 5. Publication control (KF-25): hold, quarantine and rollback
-- ===========================================================================

CREATE TABLE release_quarantines (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    git_sha text NOT NULL CHECK (git_sha ~ '^[a-f0-9]{40}$'),
    release_id uuid,
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    -- path -> sha256 of content that differed from the last safe release.
    -- NULL means the changed content could not be identified, so every
    -- descendant of git_sha stays denied until the quarantine is cleared.
    invalid_digests jsonb CHECK (invalid_digests IS NULL OR jsonb_typeof(invalid_digests) = 'object'),
    opened_at timestamptz NOT NULL DEFAULT now(),
    opened_by text NOT NULL,
    opened_generation bigint NOT NULL,
    cleared_at timestamptz,
    cleared_by text,
    clear_reason_code text CHECK (clear_reason_code IS NULL OR clear_reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    receipt_id uuid,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id),
    CHECK ((cleared_at IS NULL) = (cleared_by IS NULL) AND (cleared_at IS NULL) = (clear_reason_code IS NULL))
);
CREATE UNIQUE INDEX release_quarantine_open ON release_quarantines(workspace_id, git_sha) WHERE cleared_at IS NULL;
CREATE INDEX release_quarantine_sha ON release_quarantines(workspace_id, git_sha);

CREATE FUNCTION release_quarantines_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'release quarantines are retained' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'UPDATE' AND (OLD.workspace_id, OLD.id, OLD.git_sha, OLD.reason_code, OLD.opened_at, OLD.opened_by, OLD.opened_generation)
        IS DISTINCT FROM (NEW.workspace_id, NEW.id, NEW.git_sha, NEW.reason_code, NEW.opened_at, NEW.opened_by, NEW.opened_generation) THEN
        RAISE EXCEPTION 'the opening record of a quarantine is immutable' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cleared_at IS NOT NULL THEN
        RAISE EXCEPTION 'a cleared quarantine is immutable' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER release_quarantines_guard BEFORE UPDATE OR DELETE ON release_quarantines
    FOR EACH ROW EXECUTE FUNCTION release_quarantines_guard();

CREATE TABLE publication_control_events (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    kind text NOT NULL CHECK (kind IN ('hold', 'rollback', 'resume', 'quarantine', 'clear-quarantine')),
    outcome text NOT NULL CHECK (outcome IN ('applied', 'rejected')),
    actor text NOT NULL CHECK (actor <> ''),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    -- Stable, alert-safe code for a rejected command, such as critical-retrieval.
    outcome_code text NOT NULL DEFAULT '' CHECK (outcome_code ~ '^[a-z0-9-]{0,48}$'),
    note text NOT NULL DEFAULT '' CHECK (length(note) <= 200),
    expected_generation bigint,
    generation_before bigint NOT NULL,
    generation_after bigint NOT NULL,
    request_digest text NOT NULL CHECK (request_digest ~ '^[a-f0-9]{64}$'),
    git_sha text NOT NULL DEFAULT '',
    previous_release_id uuid,
    target_release_id uuid,
    previous_receipt_id uuid,
    target_receipt_id uuid,
    operation_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, previous_release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, target_release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, previous_receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, target_receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id)
);
-- A retried command with the same canonical payload resolves to one applied event.
CREATE UNIQUE INDEX publication_control_idempotent ON publication_control_events(workspace_id, request_digest)
    WHERE outcome = 'applied';
CREATE INDEX publication_control_order ON publication_control_events(workspace_id, seq);

CREATE FUNCTION publication_control_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        -- Deleting a whole workspace is the only way events leave the table.
        RETURN OLD;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'publication control events are immutable' USING ERRCODE = '42501';
    END IF;
    IF NEW.kind <> 'hold' AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'only the operator role may record % events', NEW.kind USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER publication_control_events_guard BEFORE INSERT OR UPDATE OR DELETE ON publication_control_events
    FOR EACH ROW EXECUTE FUNCTION publication_control_events_guard();

-- gap_release_effects is in section 14: it references execution_comparisons.

-- ===========================================================================
-- 6. Experience ingestion (KF-26)
-- ===========================================================================
-- Experience is a hypothesis input, never evidence. Rows hold sanitised, typed,
-- bounded metadata only. No raw payload, transcript, prompt, completion or tool
-- argument column exists. The app role has no UPDATE privilege on
-- experience_events.

CREATE TABLE experience_events (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    actor_id text NOT NULL CHECK (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    client_event_id text NOT NULL CHECK (client_event_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    run_id text NOT NULL CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    schema_version integer NOT NULL CHECK (schema_version = 1),
    event_type text NOT NULL CHECK (event_type IN
        ('run.started', 'knowledge.retrieved', 'knowledge.used', 'tool.completed', 'human.corrected', 'run.completed')),
    sequence bigint NOT NULL CHECK (sequence >= 0),
    occurred_at timestamptz NOT NULL,
    received_at timestamptz NOT NULL,
    source text NOT NULL CHECK (source IN ('native', 'otel-json', 'trace-json')),
    operator_actor text CHECK (operator_actor IS NULL OR operator_actor ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    trace_id text CHECK (trace_id IS NULL OR (trace_id ~ '^[0-9a-f]{32}$' AND trace_id <> repeat('0', 32))),
    span_id text CHECK (span_id IS NULL OR (span_id ~ '^[0-9a-f]{16}$' AND span_id <> repeat('0', 16))),
    parent_span_id text CHECK (parent_span_id IS NULL OR (parent_span_id ~ '^[0-9a-f]{16}$' AND parent_span_id <> repeat('0', 16))),
    task_kind text CHECK (task_kind IS NULL OR length(task_kind) BETWEEN 1 AND 128),
    tool_name text CHECK (tool_name IS NULL OR length(tool_name) BETWEEN 1 AND 128),
    outcome text CHECK (outcome IS NULL OR outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    duration_ms bigint CHECK (duration_ms IS NULL OR duration_ms >= 0),
    input_tokens bigint CHECK (input_tokens IS NULL OR input_tokens >= 0),
    output_tokens bigint CHECK (output_tokens IS NULL OR output_tokens >= 0),
    error_code text CHECK (error_code IS NULL OR error_code ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$'),
    -- Untrusted and optional. Present only for human.corrected when the
    -- deployment explicitly allows it. Never evidence, never returned to agents.
    correction_text text CHECK (correction_text IS NULL OR
        (event_type = 'human.corrected' AND octet_length(correction_text) <= 2048)),
    attributes jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(attributes) = 'object' AND pg_column_size(attributes) <= 2048),
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    expires_at timestamptz NOT NULL CHECK (expires_at >= received_at),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, actor_id, client_event_id)
);
CREATE INDEX experience_events_cursor ON experience_events(workspace_id, received_at, id);
CREATE INDEX experience_events_run ON experience_events(workspace_id, run_id, sequence);
CREATE INDEX experience_events_trace ON experience_events(workspace_id, trace_id) WHERE trace_id IS NOT NULL;
CREATE INDEX experience_events_expiry ON experience_events(workspace_id, expires_at);

CREATE TABLE experience_knowledge_links (
    workspace_id text NOT NULL,
    event_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 19),
    actor_id text NOT NULL,
    run_id text NOT NULL,
    link_kind text NOT NULL CHECK (link_kind IN ('retrieved', 'used')),
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 500),
    release_sha text NOT NULL CHECK (release_sha = 'unknown' OR release_sha ~ '^[0-9a-f]{7,64}$'),
    -- A link records what the client claimed it observed. It is not proof of use.
    provenance text NOT NULL DEFAULT 'observed' CHECK (provenance = 'observed'),
    observed_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, event_id, ordinal),
    FOREIGN KEY (workspace_id, event_id) REFERENCES experience_events(workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX experience_links_target ON experience_knowledge_links(workspace_id, knowledge_uri, release_sha);
CREATE INDEX experience_links_run ON experience_knowledge_links(workspace_id, run_id);

-- One row per run. The first actor to submit a run owns it. The row is a
-- deterministic reduction of experience_events and can be rebuilt from them.
CREATE TABLE experience_run_summaries (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    run_id text NOT NULL CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    actor_id text NOT NULL CHECK (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    reducer_version integer NOT NULL CHECK (reducer_version >= 1),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    status text NOT NULL CHECK (status IN ('in_progress', 'completed')),
    complete boolean NOT NULL,
    missing text[] NOT NULL DEFAULT '{}',
    outcome text NOT NULL CHECK (outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    outcome_source text NOT NULL CHECK (outcome_source IN ('none', 'agent_reported', 'independent_check')),
    reported_outcome text NOT NULL CHECK (reported_outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    check_ref text,
    task_kind text,
    agent_version text NOT NULL,
    model text NOT NULL,
    tool_config_version text NOT NULL,
    active_revision text NOT NULL,
    started_at timestamptz,
    completed_at timestamptz,
    first_occurred_at timestamptz NOT NULL,
    last_occurred_at timestamptz NOT NULL,
    first_received_at timestamptz NOT NULL,
    last_received_at timestamptz NOT NULL,
    duration_ms bigint CHECK (duration_ms IS NULL OR duration_ms >= 0),
    event_count integer NOT NULL CHECK (event_count >= 0),
    tool_calls integer NOT NULL,
    tool_failures integer NOT NULL,
    corrections integer NOT NULL,
    knowledge_retrieved integer NOT NULL,
    knowledge_used integer NOT NULL,
    knowledge_revisions text[] NOT NULL DEFAULT '{}',
    input_tokens bigint NOT NULL,
    output_tokens bigint NOT NULL,
    completion_conflict boolean NOT NULL,
    start_conflict boolean NOT NULL,
    sequence_conflicts integer NOT NULL,
    PRIMARY KEY (workspace_id, run_id)
);
CREATE INDEX experience_runs_cursor ON experience_run_summaries(workspace_id, created_at, run_id);
CREATE INDEX experience_runs_actor ON experience_run_summaries(workspace_id, actor_id, created_at, run_id);
CREATE INDEX experience_runs_expiry ON experience_run_summaries(workspace_id, expires_at);

-- Minimal non-content receipts. They carry a status, a reason code and a
-- digest of accepted sanitised content, never a rejected payload. A digest is
-- not anonymous. Receipts outlive event content so that a retry after content
-- expiry is reported as a duplicate and cannot resurrect deleted material.
CREATE TABLE ingestion_receipts (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    batch_id uuid NOT NULL,
    position integer NOT NULL CHECK (position >= 0),
    actor_id text NOT NULL,
    client_event_id text,
    event_id uuid,
    status text NOT NULL CHECK (status IN ('accepted', 'rejected')),
    reason_code text CHECK (reason_code IS NULL OR reason_code ~ '^[a-z_]{1,64}$'),
    payload_digest text CHECK (payload_digest IS NULL OR payload_digest ~ '^[a-f0-9]{64}$'),
    received_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at >= received_at),
    PRIMARY KEY (workspace_id, id),
    CHECK ((status = 'accepted' AND client_event_id IS NOT NULL AND event_id IS NOT NULL AND payload_digest IS NOT NULL)
        OR (status = 'rejected' AND event_id IS NULL AND payload_digest IS NULL AND reason_code IS NOT NULL))
);
CREATE UNIQUE INDEX ingestion_receipts_key ON ingestion_receipts(workspace_id, actor_id, client_event_id)
    WHERE status = 'accepted';
CREATE INDEX ingestion_receipts_rate ON ingestion_receipts(workspace_id, actor_id, received_at);
CREATE INDEX ingestion_receipts_order ON ingestion_receipts(workspace_id, received_at);
CREATE INDEX ingestion_receipts_expiry ON ingestion_receipts(workspace_id, expires_at);

-- ===========================================================================
-- 7. Learning candidates (KF-27)
-- ===========================================================================
-- A learning candidate is a ranked hypothesis derived from experience events.
-- It is never evidence, never approved knowledge and cannot publish. Rows hold
-- typed identifiers, enumerated reasons and counts only: no run text,
-- correction text, tool argument or prompt column exists. One detector
-- checkpoint and one candidate-to-gap outbox serve every detector kind.

CREATE TABLE detector_checkpoints (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    detector text NOT NULL CHECK (detector ~ '^[a-z][a-z0-9-]{1,47}$'),
    detector_version integer NOT NULL CHECK (detector_version >= 1),
    -- (received_at, id) of the last experience event fully processed. NULL
    -- means the stream is read from the beginning.
    cursor_received_at timestamptz,
    cursor_event_id uuid,
    scans bigint NOT NULL DEFAULT 0,
    events_scanned bigint NOT NULL DEFAULT 0,
    -- Cumulative work counters by reason and outcome. Low cardinality only.
    counters jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(counters) = 'object' AND pg_column_size(counters) <= 4096),
    last_scan_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, detector, detector_version),
    CHECK ((cursor_received_at IS NULL) = (cursor_event_id IS NULL))
);

CREATE TABLE learning_candidates (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    detector_version integer NOT NULL CHECK (detector_version >= 1),
    kind text NOT NULL CHECK (kind IN ('retrieval-miss', 'recurring-knowledge-failure', 'human-correction',
        'repeated-tool-misuse', 'drift', 'procedure-opportunity', 'knowledge-conflict')),
    -- Stable SHA-256 over kind, task kind, failure class, knowledge entity and
    -- observed release. Never over a message or run ID.
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    -- The same without the release. Links recurrence across revisions.
    family text NOT NULL CHECK (family ~ '^[a-f0-9]{64}$'),
    task_kind text NOT NULL CHECK (length(task_kind) BETWEEN 1 AND 128),
    failure_class text NOT NULL CHECK (failure_class ~ '^[a-z][a-z0-9_]{1,47}$'),
    entity text NOT NULL CHECK (length(entity) BETWEEN 1 AND 500),
    observed_release text NOT NULL CHECK (observed_release = 'unknown' OR observed_release ~ '^[0-9a-f]{7,64}$'),
    window_start timestamptz NOT NULL,
    first_seen timestamptz NOT NULL,
    last_seen timestamptz NOT NULL,
    distinct_run_count integer NOT NULL DEFAULT 0 CHECK (distinct_run_count >= 0),
    distinct_actor_count integer NOT NULL DEFAULT 0 CHECK (distinct_actor_count >= 0),
    correction_run_count integer NOT NULL DEFAULT 0 CHECK (correction_run_count >= 0),
    signal_count integer NOT NULL DEFAULT 0 CHECK (signal_count >= 0),
    severity text NOT NULL CHECK (severity IN ('high', 'medium', 'low')),
    -- Deterministic ordering key, not a probability.
    score integer NOT NULL DEFAULT 0 CHECK (score >= 0),
    status text NOT NULL CHECK (status IN ('observed', 'eligible', 'linked', 'dismissed', 'expired')),
    reason_codes text[] NOT NULL DEFAULT '{}',
    prior_candidate_id uuid,
    eligible_at timestamptz,
    expired_at timestamptz,
    dismissed_at timestamptz,
    dismissed_by text CHECK (dismissed_by IS NULL OR dismissed_by ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    dismiss_reason_code text CHECK (dismiss_reason_code IS NULL OR dismiss_reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    dismiss_note text CHECK (dismiss_note IS NULL OR length(dismiss_note) <= 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, detector_version, signature, window_start),
    FOREIGN KEY (workspace_id, prior_candidate_id) REFERENCES learning_candidates(workspace_id, id),
    CHECK ((status = 'dismissed') = (dismissed_at IS NOT NULL AND dismissed_by IS NOT NULL AND dismiss_reason_code IS NOT NULL)),
    CHECK ((status = 'expired') = (expired_at IS NOT NULL))
);
CREATE INDEX learning_candidates_cursor ON learning_candidates(workspace_id, created_at, id);
CREATE INDEX learning_candidates_signature ON learning_candidates(workspace_id, detector_version, signature, window_start DESC);
CREATE INDEX learning_candidates_family ON learning_candidates(workspace_id, family, created_at);
CREATE INDEX learning_candidates_status ON learning_candidates(workspace_id, status, kind, score DESC, signature);

-- Dismissal is an operator decision. The runtime role may move a candidate
-- through observed, eligible, linked and expired, and may never dismiss one or
-- reopen a dismissed one.
CREATE FUNCTION learning_candidates_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'dismissed' AND OLD.status <> 'dismissed' AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'dismissing a learning candidate requires the operator role' USING ERRCODE = '42501';
    END IF;
    IF OLD.status = 'dismissed' AND NEW.status <> 'dismissed' THEN
        RAISE EXCEPTION 'a dismissed learning candidate cannot be reopened' USING ERRCODE = '42501';
    END IF;
    IF OLD.status = 'linked' AND NEW.status NOT IN ('linked') THEN
        RAISE EXCEPTION 'a linked learning candidate keeps its gap link' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER learning_candidates_guard BEFORE UPDATE OF status ON learning_candidates
    FOR EACH ROW EXECUTE FUNCTION learning_candidates_guard();

-- One row per evidencing event. event_id is deliberately not a foreign key:
-- experience content expires under retention while the hypothesis receipt
-- remains. The second unique key means an event is attached to a signature
-- once, so replaying a page, a retry or an expired candidate cannot recount it.
CREATE TABLE candidate_signals (
    workspace_id text NOT NULL,
    candidate_id uuid NOT NULL,
    event_id uuid NOT NULL,
    detector_version integer NOT NULL,
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    run_id text NOT NULL CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    actor_id text NOT NULL CHECK (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9_]{1,47}$'),
    -- false: the signal is recorded but is ambiguous (for example confounded
    -- by an infrastructure failure in the same run) and does not count.
    counted boolean NOT NULL,
    has_correction boolean NOT NULL DEFAULT false,
    release text NOT NULL,
    occurred_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, candidate_id, event_id),
    UNIQUE (workspace_id, detector_version, signature, event_id),
    FOREIGN KEY (workspace_id, candidate_id) REFERENCES learning_candidates(workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX candidate_signals_run ON candidate_signals(workspace_id, candidate_id, run_id);

-- The candidate-to-gap outbox. A row is inserted in the same transaction that
-- moves the candidate to linked and reserves daily quota. The gap itself is
-- created idempotently from client_event_id, so a crash at any step is
-- recovered by the next dispatch.
CREATE TABLE candidate_gap_links (
    workspace_id text NOT NULL,
    candidate_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'created', 'started', 'failed')),
    client_event_id text NOT NULL CHECK (client_event_id = 'candidate:' || candidate_id::text),
    gap_id uuid,
    recurrence_of uuid,
    -- GapEffective reason of the verified gap this recurs, or '' when none.
    recurrence_effect text NOT NULL DEFAULT '',
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error_code text NOT NULL DEFAULT '' CHECK (last_error_code ~ '^[a-z0-9_-]{0,48}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    gap_created_at timestamptz,
    started_at timestamptz,
    PRIMARY KEY (workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, candidate_id) REFERENCES learning_candidates(workspace_id, id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id),
    FOREIGN KEY (workspace_id, recurrence_of) REFERENCES gap_reports(workspace_id, id),
    CHECK (state NOT IN ('created', 'started') OR gap_id IS NOT NULL)
);
CREATE INDEX candidate_gap_links_quota ON candidate_gap_links(workspace_id, created_at);
CREATE INDEX candidate_gap_links_open ON candidate_gap_links(workspace_id, state) WHERE state IN ('pending', 'created');

-- ===========================================================================
-- 8. Agentic curator (KF-28)
-- ===========================================================================
-- These tables hold budgets, digests, counts and a concise structured
-- decision. None has a column for a raw prompt, hidden reasoning, evidence
-- text or a trace payload. Replay payloads (the validated typed action a
-- restart needs) live in an expiring side table.

-- One durable budget row per attempt. The limits and the wall-clock deadline
-- are fixed on first use, so a worker restart cannot reset them. The CHECK
-- constraints make the call, fetch and step caps hold in the database even if
-- application code is wrong. Counters only move forward. Tokens may be
-- reconciled downwards when a provider reports fewer than were reserved.
CREATE TABLE curator_budgets (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    schema_version integer NOT NULL DEFAULT 1,
    max_model_calls integer NOT NULL CHECK (max_model_calls BETWEEN 1 AND 16),
    max_source_fetches integer NOT NULL CHECK (max_source_fetches BETWEEN 1 AND 100),
    max_tokens integer NOT NULL CHECK (max_tokens BETWEEN 128 AND 100000),
    max_tool_steps integer NOT NULL CHECK (max_tool_steps BETWEEN 1 AND 40),
    max_wall_ms bigint NOT NULL CHECK (max_wall_ms BETWEEN 1000 AND 600000),
    max_evidence_bytes integer NOT NULL CHECK (max_evidence_bytes BETWEEN 1024 AND 262144),
    max_output_tokens integer NOT NULL CHECK (max_output_tokens BETWEEN 128 AND 8000),
    model_calls integer NOT NULL DEFAULT 0 CHECK (model_calls >= 0),
    source_fetches integer NOT NULL DEFAULT 0 CHECK (source_fetches >= 0),
    tool_steps integer NOT NULL DEFAULT 0 CHECK (tool_steps >= 0),
    tokens_committed bigint NOT NULL DEFAULT 0 CHECK (tokens_committed >= 0),
    evidence_bytes bigint NOT NULL DEFAULT 0 CHECK (evidence_bytes >= 0),
    token_overage boolean NOT NULL DEFAULT false,
    exhausted_reason text NOT NULL DEFAULT '' CHECK (exhausted_reason ~ '^[a-z-]{0,32}$'),
    -- Idempotency keys of reservations and settlements already applied.
    reserved_keys text[] NOT NULL DEFAULT '{}' CHECK (cardinality(reserved_keys) <= 400),
    started_at timestamptz NOT NULL,
    deadline_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, attempt_id),
    FOREIGN KEY (workspace_id, attempt_id) REFERENCES investigation_attempts(workspace_id, id),
    CHECK (model_calls <= max_model_calls),
    CHECK (source_fetches <= max_source_fetches),
    CHECK (tool_steps <= max_tool_steps),
    CHECK (evidence_bytes <= max_evidence_bytes),
    CHECK (deadline_at > started_at)
);

CREATE FUNCTION curator_budgets_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.workspace_id <> OLD.workspace_id OR NEW.attempt_id <> OLD.attempt_id
       OR NEW.max_model_calls <> OLD.max_model_calls OR NEW.max_source_fetches <> OLD.max_source_fetches
       OR NEW.max_tokens <> OLD.max_tokens OR NEW.max_tool_steps <> OLD.max_tool_steps
       OR NEW.max_wall_ms <> OLD.max_wall_ms OR NEW.max_evidence_bytes <> OLD.max_evidence_bytes
       OR NEW.max_output_tokens <> OLD.max_output_tokens
       OR NEW.started_at <> OLD.started_at OR NEW.deadline_at <> OLD.deadline_at THEN
        RAISE EXCEPTION 'curator budget limits are fixed for an attempt' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.model_calls < OLD.model_calls OR NEW.source_fetches < OLD.source_fetches
       OR NEW.tool_steps < OLD.tool_steps OR NEW.evidence_bytes < OLD.evidence_bytes THEN
        RAISE EXCEPTION 'curator budget counters only increase' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.token_overage AND NOT NEW.token_overage THEN
        RAISE EXCEPTION 'token overage cannot be cleared' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.exhausted_reason <> '' AND NEW.exhausted_reason <> OLD.exhausted_reason THEN
        RAISE EXCEPTION 'the exhaustion reason is fixed once set' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER curator_budgets_guard BEFORE UPDATE ON curator_budgets
    FOR EACH ROW EXECUTE FUNCTION curator_budgets_guard();

-- Immutable action ledger. It records what was done, with digests and counts.
CREATE TABLE curator_actions (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    seq integer NOT NULL CHECK (seq >= 0),
    step integer NOT NULL CHECK (step >= -1),
    try integer NOT NULL DEFAULT 0 CHECK (try >= 0),
    kind text NOT NULL CHECK (kind IN ('gather', 'extract', 'model', 'tool', 'validate', 'decide')),
    name text NOT NULL CHECK (length(name) <= 64),
    input_digest text NOT NULL DEFAULT '' CHECK (input_digest ~ '^(sha256:[0-9a-f]{64})?$'),
    output_digest text NOT NULL DEFAULT '' CHECK (output_digest ~ '^(sha256:[0-9a-f]{64})?$'),
    evidence_ids text[] NOT NULL DEFAULT '{}' CHECK (cardinality(evidence_ids) <= 100),
    duration_ms bigint NOT NULL DEFAULT 0 CHECK (duration_ms >= 0),
    input_tokens integer NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens integer NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    outcome text NOT NULL CHECK (outcome IN ('ok', 'denied', 'invalid', 'rejected', 'rate-limited', 'unavailable', 'budget-exhausted', 'token-overage')),
    reason text NOT NULL DEFAULT '' CHECK (length(reason) <= 80),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, attempt_id, seq),
    UNIQUE (workspace_id, attempt_id, step, kind, try),
    FOREIGN KEY (workspace_id, attempt_id) REFERENCES investigation_attempts(workspace_id, id)
);

CREATE FUNCTION curator_immutable_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% rows are immutable', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END $$;
CREATE TRIGGER curator_actions_immutable BEFORE UPDATE ON curator_actions
    FOR EACH ROW EXECUTE FUNCTION curator_immutable_guard();

-- The validated typed action of a completed model step, so a restart replays
-- the step instead of calling the provider again. It expires with workspace
-- retention. It is the parsed action, never the prompt.
CREATE TABLE curator_payloads (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    seq integer NOT NULL,
    payload jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object' AND pg_column_size(payload) <= 65536),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, attempt_id, seq),
    FOREIGN KEY (workspace_id, attempt_id, seq) REFERENCES curator_actions(workspace_id, attempt_id, seq)
);
CREATE INDEX curator_payloads_expiry ON curator_payloads(workspace_id, expires_at);

-- The final structured decision. Claims carry subject, predicate, value,
-- scope and evidence spans by snapshot, digest, range and quote hash. No
-- quote is stored in the typed columns. body holds the full decision for
-- replay and the edits also live in proposals.edits. The deterministic
-- synthesis of a skill from a procedure candidate is method 'procedure'.
CREATE TABLE curator_decisions (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    gap_id uuid NOT NULL,
    schema_version integer NOT NULL CHECK (schema_version >= 1),
    decision text NOT NULL CHECK (decision IN ('update', 'create-skill', 'no-change', 'insufficient-evidence', 'escalate')),
    method text NOT NULL CHECK (method IN ('extractor', 'model', 'legacy-model', 'procedure', 'none')),
    abstain_reason text NOT NULL DEFAULT '' CHECK (abstain_reason ~ '^[a-z-]{0,48}$'),
    reason_detail text NOT NULL DEFAULT '' CHECK (length(reason_detail) <= 120),
    risk_level text NOT NULL CHECK (risk_level IN ('low', 'medium', 'high')),
    base_sha text NOT NULL DEFAULT '',
    base_tree_digest text NOT NULL DEFAULT '',
    prompt_version text NOT NULL DEFAULT '' CHECK (length(prompt_version) <= 40),
    model_name text NOT NULL DEFAULT '' CHECK (length(model_name) <= 120),
    summary text NOT NULL CHECK (length(summary) <= 1200),
    uncertainty text NOT NULL DEFAULT '' CHECK (length(uncertainty) <= 400),
    ack_required integer NOT NULL DEFAULT 0 CHECK (ack_required >= 0),
    claims jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(claims) = 'array' AND pg_column_size(claims) <= 65536),
    operations jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(operations) = 'array' AND pg_column_size(operations) <= 16384),
    affected_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(affected_uris) <= 20),
    experience_ids text[] NOT NULL DEFAULT '{}' CHECK (cardinality(experience_ids) <= 50),
    feedback_ids text[] NOT NULL DEFAULT '{}' CHECK (cardinality(feedback_ids) <= 50),
    evaluation_intent jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(evaluation_intent) = 'object' AND pg_column_size(evaluation_intent) <= 4096),
    budget_use jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(budget_use) = 'object' AND pg_column_size(budget_use) <= 2048),
    decision_digest text NOT NULL CHECK (decision_digest ~ '^[0-9a-f]{64}$'),
    -- The complete decision, so a retried activity returns the same answer even
    -- when it stopped between recording the decision and writing the proposal.
    body jsonb NOT NULL CHECK (jsonb_typeof(body) = 'object' AND pg_column_size(body) <= 262144),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, attempt_id),
    FOREIGN KEY (workspace_id, attempt_id) REFERENCES investigation_attempts(workspace_id, id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id)
);
CREATE INDEX curator_decisions_gap ON curator_decisions(workspace_id, gap_id, created_at);
CREATE TRIGGER curator_decisions_immutable BEFORE UPDATE ON curator_decisions
    FOR EACH ROW EXECUTE FUNCTION curator_immutable_guard();

-- ===========================================================================
-- 9. Feedback classification (KF-29)
-- ===========================================================================
--   feedback                  immutable observation (section 3)
--   feedback_classifications  append-only classification history
--   feedback_current          latest classification per feedback (security invoker)
--   proposal_feedback_links   one row per proposal and feedback, with a disposition
--   review_corrections        semantic diff of what a human changed in a pull request

-- A row is never updated. The latest seq is current.
CREATE TABLE feedback_classifications (
    workspace_id text NOT NULL,
    feedback_id uuid NOT NULL,
    seq integer NOT NULL CHECK (seq >= 1),
    kind text NOT NULL CHECK (kind IN ('domain-correction', 'procedure-correction', 'data-access-correction',
        'user-preference', 'task-context', 'temporary-exception', 'review-comment', 'unknown')),
    scope text NOT NULL CHECK (scope IN ('task', 'actor', 'team', 'workspace')),
    scope_id text NOT NULL CHECK (length(scope_id) BETWEEN 1 AND 128),
    valid_from timestamptz NOT NULL,
    valid_until timestamptz,
    authority text NOT NULL CHECK (authority IN ('unverified', 'reviewer-attested', 'source-backed')),
    -- A stable reason code. It is not a probability and not a calibrated score.
    confidence_reason text NOT NULL CHECK (confidence_reason ~ '^[a-z0-9][a-z0-9:+_-]{0,79}$'),
    status text NOT NULL CHECK (status IN ('new', 'classified', 'linked', 'dismissed', 'expired')),
    classifier text NOT NULL CHECK (classifier IN ('deterministic', 'model', 'reviewer', 'operator', 'system', 'evidence-validator', 'retention')),
    classifier_version text NOT NULL CHECK (classifier_version ~ '^[a-z0-9][a-z0-9._-]{0,39}$'),
    decided_by text CHECK (decided_by IS NULL OR decided_by ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    reason_code text NOT NULL DEFAULT '' CHECK (reason_code ~ '^[a-z0-9-]{0,48}$'),
    note text NOT NULL DEFAULT '' CHECK (length(note) <= 200),
    -- Named owner of a temporary exception. Recorded by a reviewer.
    policy_owner text CHECK (policy_owner IS NULL OR policy_owner ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    -- Only the evidence validator sets source-backed, and it records the digest
    -- of the proposal evidence that backed the claim.
    evidence_digest text NOT NULL DEFAULT '' CHECK (evidence_digest ~ '^([a-f0-9]{64})?$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, feedback_id, seq),
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE CASCADE,
    CHECK (valid_until IS NULL OR valid_until > valid_from),
    -- A status change by the system copies the earlier authority, so these
    -- constraints require the proof to travel with the row, not who wrote it.
    -- The application sets source-backed only through the evidence validator
    -- and reviewer-attested only through an authenticated reviewer action.
    CHECK (authority <> 'source-backed' OR evidence_digest <> ''),
    CHECK (authority <> 'reviewer-attested' OR (decided_by IS NOT NULL AND reason_code <> '')),
    CHECK (classifier NOT IN ('reviewer', 'operator') OR (decided_by IS NOT NULL AND reason_code <> '')),
    CHECK (scope <> 'workspace' OR scope_id = workspace_id),
    -- An expiry-less temporary exception is queued for a person. It never
    -- becomes a usable classification, so it cannot turn into a permanent rule.
    CHECK (kind <> 'temporary-exception' OR status IN ('new', 'dismissed', 'expired') OR valid_until IS NOT NULL)
);
CREATE INDEX feedback_classifications_cursor ON feedback_classifications (workspace_id, created_at, feedback_id);

CREATE FUNCTION feedback_classifications_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'feedback classifications are append-only' USING ERRCODE = 'check_violation';
END $$;
CREATE TRIGGER feedback_classifications_immutable BEFORE UPDATE ON feedback_classifications
    FOR EACH ROW EXECUTE FUNCTION feedback_classifications_guard();

CREATE VIEW feedback_current WITH (security_invoker = true) AS
    SELECT DISTINCT ON (c.workspace_id, c.feedback_id) c.*
      FROM feedback_classifications c
     ORDER BY c.workspace_id, c.feedback_id, c.seq DESC;

-- Links between a proposal and the feedback it considered or cited.
CREATE TABLE proposal_feedback_links (
    workspace_id text NOT NULL,
    proposal_id uuid NOT NULL,
    feedback_id uuid NOT NULL,
    attempt_id uuid,
    gap_id uuid,
    -- cited: the proposal used it as a lead. considered: offered, not used.
    -- merged, rejected, superseded: what became of the proposal.
    -- duplicate: another active proposal already cites it for the same paths.
    disposition text NOT NULL CHECK (disposition IN ('considered', 'cited', 'merged', 'rejected', 'superseded', 'duplicate')),
    classification_seq integer NOT NULL CHECK (classification_seq >= 1),
    classifier_version text NOT NULL,
    affected_paths text[] NOT NULL DEFAULT '{}' CHECK (cardinality(affected_paths) <= 40),
    -- Digests of the attempt evidence when linked. A later attempt may reuse the
    -- feedback only when it holds evidence this set does not.
    evidence_digests text[] NOT NULL DEFAULT '{}' CHECK (cardinality(evidence_digests) <= 100),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, proposal_id, feedback_id),
    -- Deleting a proposal or a feedback removes its links. Retention never
    -- deletes feedback that still has one.
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id, classification_seq) REFERENCES feedback_classifications(workspace_id, feedback_id, seq) ON DELETE CASCADE
);
CREATE INDEX proposal_feedback_links_feedback ON proposal_feedback_links (workspace_id, feedback_id, disposition);
CREATE INDEX proposal_feedback_links_gap ON proposal_feedback_links (workspace_id, gap_id);

-- Semantic diff of human changes to a proposal. The excerpt is sanitised and
-- bounded. The audit chain never carries it.
CREATE TABLE review_corrections (
    workspace_id text NOT NULL,
    id uuid NOT NULL,
    proposal_id uuid NOT NULL,
    pr_number integer NOT NULL CHECK (pr_number >= 0),
    base_sha text NOT NULL DEFAULT '',
    head_sha text NOT NULL DEFAULT '',
    merge_sha text NOT NULL,
    path text NOT NULL CHECK (length(path) BETWEEN 1 AND 500),
    -- review-edit: proposal tree to approved head. merge-edit: approved head to merged tree.
    stage text NOT NULL CHECK (stage IN ('review-edit', 'merge-edit')),
    change_kind text NOT NULL CHECK (change_kind IN ('addition', 'deletion', 'replacement')),
    change_digest text NOT NULL CHECK (change_digest ~ '^[a-f0-9]{64}$'),
    added_lines integer NOT NULL CHECK (added_lines >= 0),
    removed_lines integer NOT NULL CHECK (removed_lines >= 0),
    attribution text NOT NULL CHECK (attribution IN ('forge-verified', 'unknown')),
    attributed_actor text CHECK (attributed_actor IS NULL OR attributed_actor ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    feedback_id uuid,
    -- Why no feedback row was made: a secret in the text, no text, or a quota.
    withheld_reason text NOT NULL DEFAULT '' CHECK (withheld_reason ~ '^[a-z-]{0,40}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, proposal_id, pr_number, change_digest),
    CHECK ((attribution = 'forge-verified') = (attributed_actor IS NOT NULL)),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE SET NULL (feedback_id)
);
CREATE INDEX review_corrections_proposal ON review_corrections (workspace_id, proposal_id, created_at, id);

-- ===========================================================================
-- 10. Source connectors and access (KF-31)
-- ===========================================================================
-- Incremental source connectors, drift detection and the source access state
-- that serving, publication, evaluation and rollback all consult. A release
-- without a manifest has no complete reverse links, so a revocation holds the
-- workspace instead of guessing.

-- Per-source position. cursor is an opaque provider value (a delta token, for
-- example) that only the server reads and never logs. It advances in the same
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

-- The current known state of each object. It is what a change is compared
-- with, and the seen marker is how a complete listing proves a deletion.
-- authz_tags are workspace-relative principal ids; empty tags never hide an
-- object (see source_access_allowed).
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
CREATE INDEX knowledge_source_links_release ON knowledge_source_links (workspace_id, release_id);

-- A release has a manifest only when every item's cited source was resolved to
-- a registered source. A release without one has incomplete links, so a
-- revocation cannot say which items it affects.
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
-- candidate itself is an ordinary learning candidate of kind 'drift'.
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
-- all ask this function, so they cannot disagree. A source object may be
-- shared when
--   * the operator configured the source as workspace-shareable and the
--     attestation, if any, has not expired,
--   * the last permission check says allow and has not expired,
--   * the object is not revoked, and is not a known deletion of a source that
--     withdraws on delete, and
--   * the object is untagged, or the caller's akf.authz_tags overlap its tags.
--     A caller with no tags sees a tagged object only when the source is
--     acl: workspace-open (acl_untagged_open), the explicit operator opt-out
--     (ADR 0014).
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

-- ===========================================================================
-- 11. Procedure mining (KF-30)
-- ===========================================================================
-- A procedure candidate is a hypothesis that an ordered pattern of allowed tool
-- calls repeatedly passed an independent objective check. It is never evidence,
-- never approved knowledge and cannot publish. Rows hold typed identifiers,
-- enumerated reasons, counts and abstract action shapes: tool names from the
-- trusted allowlist and identifiers of purposes and parameter schemas. No tool
-- argument, tool result, prompt, transcript, run text or correction text column
-- exists. The shared learning candidate tables carry the kind
-- 'procedure-opportunity'.

-- One row per run that is proof-bearing for a pattern. The signature is the
-- shared learning_candidates signature, so a run is linked to a candidate
-- family by the same identity the scanner uses. role is how the run counts:
--   success          a distinct run with its own independent proof
--   counterexample   the same pattern failed its independent check, or a
--                    person durably corrected it
--   duplicate-proof  a run that re-used the proof reference of another run and
--                    so adds no support
CREATE TABLE procedure_run_links (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    run_id text NOT NULL CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    role text NOT NULL CHECK (role IN ('success', 'counterexample', 'duplicate-proof')),
    counter_kind text NOT NULL DEFAULT '' CHECK (counter_kind IN ('', 'check-failed', 'human-correction')),
    actor_id text NOT NULL CHECK (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    -- The independent check reference the client reported. The service stores
    -- it and does not verify it.
    proof_id text NOT NULL CHECK (proof_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    event_id uuid NOT NULL,
    task_kind text NOT NULL CHECK (length(task_kind) BETWEEN 1 AND 128),
    scope text NOT NULL CHECK (length(scope) BETWEEN 1 AND 500),
    -- Knowledge URIs the run cited. They bound the scope of the pattern.
    entities text[] NOT NULL DEFAULT '{}' CHECK (cardinality(entities) <= 3),
    release text NOT NULL CHECK (release = 'unknown' OR release ~ '^[0-9a-f]{7,64}$'),
    agent_version text NOT NULL CHECK (length(agent_version) BETWEEN 1 AND 64),
    duration_ms bigint CHECK (duration_ms IS NULL OR duration_ms >= 0),
    steps jsonb NOT NULL CHECK (jsonb_typeof(steps) = 'array' AND pg_column_size(steps) <= 6144),
    observed_at timestamptz NOT NULL,
    resolved_at timestamptz,
    resolved_by text CHECK (resolved_by IS NULL OR resolved_by ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    resolve_reason text CHECK (resolve_reason IS NULL OR resolve_reason ~ '^[a-z][a-z0-9-]{2,47}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, signature, run_id),
    CHECK ((role = 'counterexample') = (counter_kind <> '')),
    CHECK ((resolved_at IS NULL) = (resolved_by IS NULL AND resolve_reason IS NULL)),
    CHECK (resolved_at IS NULL OR role = 'counterexample')
);
CREATE INDEX procedure_run_links_window ON procedure_run_links(workspace_id, signature, role, observed_at);
CREATE INDEX procedure_run_links_task ON procedure_run_links(workspace_id, task_kind, scope, observed_at);
-- A proof reference supports one run of a pattern only.
CREATE UNIQUE INDEX procedure_run_links_proof ON procedure_run_links(workspace_id, signature, proof_id) WHERE role = 'success';

-- Resolving a counterexample is an operator decision, like dismissing a
-- candidate. The runtime role may insert links and move a run between roles,
-- and may never set or clear a resolution.
CREATE FUNCTION procedure_run_links_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.resolved_at IS NOT NULL AND NOT akf_is_operator() THEN
            RAISE EXCEPTION 'resolving a procedure counterexample requires the operator role' USING ERRCODE = '42501';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.resolved_at IS DISTINCT FROM OLD.resolved_at OR NEW.resolved_by IS DISTINCT FROM OLD.resolved_by
        OR NEW.resolve_reason IS DISTINCT FROM OLD.resolve_reason) AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'resolving a procedure counterexample requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER procedure_run_links_guard BEFORE INSERT OR UPDATE ON procedure_run_links
    FOR EACH ROW EXECUTE FUNCTION procedure_run_links_guard();

-- The procedure view of one learning candidate. It is derived: every count can
-- be recomputed from procedure_run_links, and the support and uncertainty
-- figures describe observed correlation, never a cause.
CREATE TABLE procedure_candidates (
    workspace_id text NOT NULL,
    candidate_id uuid NOT NULL,
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    task_kind text NOT NULL,
    scope text NOT NULL,
    entities text[] NOT NULL DEFAULT '{}' CHECK (cardinality(entities) <= 3),
    steps jsonb NOT NULL CHECK (jsonb_typeof(steps) = 'array' AND pg_column_size(steps) <= 6144),
    support_runs integer NOT NULL DEFAULT 0 CHECK (support_runs >= 0),
    distinct_actors integer NOT NULL DEFAULT 0 CHECK (distinct_actors >= 0),
    counterexamples integer NOT NULL DEFAULT 0 CHECK (counterexamples >= 0),
    -- Other successful patterns for the same task and scope.
    competing integer NOT NULL DEFAULT 0 CHECK (competing >= 0),
    -- Lower bound of a 95 percent Wilson interval on support/(support+counter),
    -- as a whole percentage. It is an uncertainty figure, not a probability of
    -- success and not a claim about cause.
    success_lower_pct integer NOT NULL DEFAULT 0 CHECK (success_lower_pct BETWEEN 0 AND 100),
    escalated boolean NOT NULL DEFAULT false,
    escalated_at timestamptz,
    existing_skill_refs text[] NOT NULL DEFAULT '{}' CHECK (cardinality(existing_skill_refs) <= 5),
    overlap_sha text NOT NULL DEFAULT '',
    first_run_at timestamptz NOT NULL,
    last_run_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, candidate_id) REFERENCES learning_candidates(workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX procedure_candidates_signature ON procedure_candidates(workspace_id, signature);
CREATE INDEX procedure_candidates_task ON procedure_candidates(workspace_id, task_kind, scope);

-- One receipt per synthesised candidate: what the curator proposed and how a
-- human decided. It is derived from the gap, the proposal and the merge link,
-- so repeating the derivation changes nothing.
CREATE TABLE procedure_synthesis_receipts (
    workspace_id text NOT NULL,
    id uuid NOT NULL,
    candidate_id uuid NOT NULL,
    gap_id uuid,
    proposal_id uuid,
    status text NOT NULL CHECK (status IN ('pending', 'abstained', 'proposed', 'rejected', 'merged')),
    decision text NOT NULL DEFAULT '' CHECK (decision IN ('', 'update', 'create-skill', 'no-change', 'escalate', 'insufficient-evidence')),
    target_paths text[] NOT NULL DEFAULT '{}' CHECK (cardinality(target_paths) <= 8),
    support_runs integer NOT NULL CHECK (support_runs >= 0),
    counterexamples integer NOT NULL CHECK (counterexamples >= 0),
    source_digests text[] NOT NULL DEFAULT '{}' CHECK (cardinality(source_digests) <= 16),
    effectiveness text NOT NULL DEFAULT 'unmeasured' CHECK (effectiveness IN ('unmeasured', 'improved', 'not-improved')),
    merged_at timestamptz,
    -- New failure evidence for the same pattern after a merge.
    recurrence_count integer NOT NULL DEFAULT 0 CHECK (recurrence_count >= 0),
    last_recurrence_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, candidate_id) REFERENCES learning_candidates(workspace_id, id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id)
);

-- ===========================================================================
-- 12. Knowledge lifecycle, claim authority and conflicts (KF-33)
-- ===========================================================================
-- An item with no lifecycle metadata is served, reported as incomplete, holds
-- no claim authority and has no review record.

-- One row per claim an item of a release makes. The id is derived from the
-- item, the claim identity, the value and the content digest, so it is the same
-- in every release that carries the same text. Authority is assigned by the
-- server from the workspace's authority policy and the item's registered
-- sources. It is never read from the document.
CREATE TABLE knowledge_claims (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    identity_key text NOT NULL CHECK (identity_key ~ '^[a-f0-9]{64}$'),
    domain text NOT NULL DEFAULT '' CHECK (length(domain) <= 128),
    entity text NOT NULL CHECK (length(entity) BETWEEN 1 AND 500),
    predicate text NOT NULL CHECK (predicate ~ '^[a-z][a-z0-9._-]{0,63}$'),
    normalized_value text NOT NULL CHECK (length(normalized_value) BETWEEN 1 AND 200),
    scope text NOT NULL DEFAULT '' CHECK (length(scope) <= 128),
    valid_from timestamptz,
    valid_until timestamptz,
    -- Byte ranges of the exact quote in the item, as digest:start-end. No text.
    source_span_ids text[] NOT NULL DEFAULT '{}' CHECK (cardinality(source_span_ids) <= 8),
    origin text NOT NULL CHECK (origin IN ('contract', 'pattern', 'declared', 'model')),
    authority_rank integer NOT NULL DEFAULT 0 CHECK (authority_rank >= 0),
    authority_rule text NOT NULL DEFAULT '' CHECK (authority_rule ~ '^[a-z0-9][a-z0-9_.-]{0,62}$' OR authority_rule = ''),
    authority_source text NOT NULL DEFAULT '' CHECK (length(authority_source) <= 63),
    snapshot_digest text NOT NULL DEFAULT '' CHECK (snapshot_digest ~ '^[a-f0-9]{0,64}$'),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    policy_version text NOT NULL CHECK (length(policy_version) BETWEEN 1 AND 64),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK (valid_until IS NULL OR valid_from IS NULL OR valid_until > valid_from),
    -- A model proposal is a lead. It never carries rank.
    CHECK (origin <> 'model' OR authority_rank = 0)
);
CREATE INDEX knowledge_claims_identity ON knowledge_claims (workspace_id, release_id, identity_key);
CREATE INDEX knowledge_claims_uri ON knowledge_claims (workspace_id, release_id, knowledge_uri);

-- A conflict is one distinct disagreement. The signature is a digest over the
-- claim identity and the claim ids, which themselves commit to the content, so
-- it is stable across scans and releases while the disagreement is unchanged.
-- A scan upserts on it, which makes repeated and concurrent scans idempotent.
CREATE TABLE claim_conflicts (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    identity_key text NOT NULL CHECK (identity_key ~ '^[a-f0-9]{64}$'),
    domain text NOT NULL DEFAULT '' CHECK (length(domain) <= 128),
    entity text NOT NULL CHECK (length(entity) BETWEEN 1 AND 500),
    predicate text NOT NULL CHECK (predicate ~ '^[a-z][a-z0-9._-]{0,63}$'),
    scope text NOT NULL DEFAULT '' CHECK (length(scope) <= 128),
    status text NOT NULL CHECK (status IN ('open', 'acknowledged', 'resolved')),
    -- escalated: no explicit precedence decides it, so the owner decides.
    -- correction-candidate: configured precedence names the authoritative
    -- claim and a reviewed correction of the other is proposed.
    resolution text NOT NULL CHECK (resolution IN ('escalated', 'correction-candidate')),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{1,47}$'),
    claim_ids uuid[] NOT NULL CHECK (cardinality(claim_ids) BETWEEN 2 AND 16),
    knowledge_uris text[] NOT NULL CHECK (cardinality(knowledge_uris) BETWEEN 1 AND 16),
    preferred_claim_id uuid,
    target_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(target_uris) <= 16),
    owners text[] NOT NULL DEFAULT '{}' CHECK (cardinality(owners) <= 16),
    policy_version text NOT NULL CHECK (length(policy_version) BETWEEN 1 AND 64),
    first_release_id uuid NOT NULL,
    last_release_id uuid NOT NULL,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    reopened integer NOT NULL DEFAULT 0 CHECK (reopened >= 0),
    acknowledged_by text,
    acknowledged_at timestamptz,
    resolved_at timestamptz,
    resolved_by text,
    resolved_reason text CHECK (resolved_reason IS NULL OR resolved_reason ~ '^[a-z][a-z0-9-]{1,47}$'),
    resolved_release_id uuid,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, signature),
    FOREIGN KEY (workspace_id, first_release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, last_release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK ((status = 'resolved') = (resolved_at IS NOT NULL AND resolved_reason IS NOT NULL)),
    CHECK ((resolution = 'correction-candidate') = (preferred_claim_id IS NOT NULL))
);
CREATE INDEX claim_conflicts_status ON claim_conflicts (workspace_id, status, first_seen_at, id);

-- Append-only record of lifecycle transitions. It holds reason codes, URIs and
-- release and generation numbers, never item text or source content.
CREATE TABLE knowledge_lifecycle_events (
    workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    event_kind text NOT NULL CHECK (event_kind IN ('review-due', 'review-overdue', 'expired', 'not-yet-valid', 'withdrawn', 'reinstated',
        'source-withdrawn', 'conflict-opened', 'conflict-acknowledged', 'conflict-resolved', 'review-task-closed')),
    from_state text NOT NULL DEFAULT '' CHECK (from_state ~ '^[a-z-]{0,32}$'),
    to_state text NOT NULL CHECK (to_state ~ '^[a-z-]{1,32}$'),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{1,47}$'),
    actor text NOT NULL CHECK (actor <> ''),
    release_id uuid,
    source_id text,
    policy_version text NOT NULL DEFAULT '' CHECK (length(policy_version) <= 64),
    generation bigint,
    -- A scheduler or scan that repeats an observation uses the same key, so the
    -- event is written once.
    dedupe_key text CHECK (dedupe_key IS NULL OR length(dedupe_key) <= 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id)
);
CREATE INDEX knowledge_lifecycle_events_order ON knowledge_lifecycle_events (workspace_id, seq);
CREATE INDEX knowledge_lifecycle_events_uri ON knowledge_lifecycle_events (workspace_id, knowledge_uri, seq);
CREATE UNIQUE INDEX knowledge_lifecycle_events_dedupe ON knowledge_lifecycle_events (workspace_id, dedupe_key) WHERE dedupe_key IS NOT NULL;

CREATE FUNCTION knowledge_lifecycle_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'knowledge lifecycle events are append-only' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER knowledge_lifecycle_events_guard BEFORE UPDATE OR DELETE ON knowledge_lifecycle_events
    FOR EACH ROW EXECUTE FUNCTION knowledge_lifecycle_events_guard();

-- The deny overlay. An active row denies the URI in every release and every
-- historical read, whatever the item's own status says. Only the operator
-- role inserts one. The runtime role may only lift it, and only by naming the
-- release that remediated it. A row is never deleted and never edited
-- otherwise, so the history of who withdrew what and when is retained.
CREATE TABLE knowledge_withdrawals (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    source_id text,
    -- The active release when the item was withdrawn.
    release_id uuid,
    -- knowledge_content_digest of the withdrawn text. Empty means it could not
    -- be identified, and then no promotion lifts the withdrawal.
    content_digest text NOT NULL DEFAULT '' CHECK (content_digest ~ '^[a-f0-9]{0,64}$'),
    active boolean NOT NULL DEFAULT true,
    withdrawn_by text NOT NULL CHECK (withdrawn_by <> ''),
    withdrawn_at timestamptz NOT NULL DEFAULT now(),
    generation_after bigint NOT NULL,
    lifted_at timestamptz,
    lifted_release_id uuid,
    lift_reason text CHECK (lift_reason IS NULL OR lift_reason ~ '^[a-z][a-z0-9-]{2,47}$'),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, lifted_release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK (active = (lifted_at IS NULL)),
    CHECK ((lifted_at IS NULL) = (lifted_release_id IS NULL)),
    CHECK ((lifted_at IS NULL) = (lift_reason IS NULL))
);
CREATE UNIQUE INDEX knowledge_withdrawals_active ON knowledge_withdrawals (workspace_id, knowledge_uri) WHERE active;
CREATE INDEX knowledge_withdrawals_uri ON knowledge_withdrawals (workspace_id, knowledge_uri, withdrawn_at);

CREATE FUNCTION knowledge_withdrawals_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'knowledge withdrawals are retained' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NOT akf_is_operator() THEN
            RAISE EXCEPTION 'withdrawing knowledge requires the operator role' USING ERRCODE = '42501';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT (OLD.active AND NOT NEW.active AND NEW.lifted_release_id IS NOT NULL
        AND (OLD.workspace_id, OLD.id, OLD.knowledge_uri, OLD.reason_code, OLD.source_id, OLD.release_id, OLD.content_digest, OLD.withdrawn_by,
             OLD.withdrawn_at, OLD.generation_after)
        IS NOT DISTINCT FROM
            (NEW.workspace_id, NEW.id, NEW.knowledge_uri, NEW.reason_code, NEW.source_id, NEW.release_id, NEW.content_digest, NEW.withdrawn_by,
             NEW.withdrawn_at, NEW.generation_after)) THEN
        RAISE EXCEPTION 'a withdrawal can only be lifted by a remediation release' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER knowledge_withdrawals_guard BEFORE INSERT OR UPDATE OR DELETE ON knowledge_withdrawals
    FOR EACH ROW EXECUTE FUNCTION knowledge_withdrawals_guard();

-- Whether an operator withdrawal denies the URI. strict is false only for a
-- private candidate read, where an unchanged withdrawn text stays denied and a
-- changed text can be read so the remediation can be evaluated.
CREATE FUNCTION knowledge_withdrawn(ws text, uri text, title text, description text, body text, strict boolean) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM knowledge_withdrawals w
        WHERE w.workspace_id = ws AND w.knowledge_uri = uri AND w.active
          AND (strict OR w.content_digest = '' OR w.content_digest = knowledge_content_digest(title, description, body)))
$$;

-- Review work a person owes before guidance goes stale, and the escalation of
-- a conflict that no configured precedence decides. A task closes only when a
-- release shows the review happened, or the item is gone. It records no text.
CREATE TABLE review_tasks (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    kind text NOT NULL CHECK (kind IN ('review-due', 'conflict')),
    state text NOT NULL CHECK (state IN ('open', 'acknowledged', 'closed')),
    due_at timestamptz NOT NULL,
    owner text NOT NULL DEFAULT '' CHECK (length(owner) <= 128),
    release_id uuid,
    conflict_id uuid,
    dedupe_key text NOT NULL CHECK (length(dedupe_key) BETWEEN 1 AND 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    acknowledged_by text,
    acknowledged_at timestamptz,
    closed_at timestamptz,
    close_reason text CHECK (close_reason IS NULL OR close_reason ~ '^[a-z][a-z0-9-]{1,47}$'),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, dedupe_key),
    FOREIGN KEY (workspace_id, conflict_id) REFERENCES claim_conflicts (workspace_id, id),
    CHECK ((state = 'closed') = (closed_at IS NOT NULL AND close_reason IS NOT NULL))
);
CREATE INDEX review_tasks_open ON review_tasks (workspace_id, state, due_at, id);

-- ===========================================================================
-- 13. Retrieval sections and embeddings (KF-34)
-- ===========================================================================

-- One row per citable section of an item. The text is the exact byte range
-- body[byte_start:byte_end] of the item, so a citation can be checked against
-- the item. section_id is stable for the same text in the same position.
--
-- The index writes search_section and search_document (the section vector and
-- the match vector with the item title and description) using the workspace's
-- text-search configuration, and search reads them (ADR 0018). The generated
-- document (english) is the fallback for a row whose stored vectors are empty.
-- No index is built on the stored vectors: under FORCE ROW LEVEL SECURITY
-- PostgreSQL does not use a GIN index for the full-text and trigram operators
-- on the app role, because those operators are not leakproof.
CREATE TABLE knowledge_sections (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    knowledge_item_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 9999),
    section_id text NOT NULL CHECK (section_id ~ '^s[0-9]{1,4}-[a-f0-9]{12}$'),
    heading_path text NOT NULL DEFAULT '' CHECK (octet_length(heading_path) <= 500),
    body text NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 16384),
    body_digest text NOT NULL CHECK (body_digest ~ '^[a-f0-9]{64}$'),
    byte_start integer NOT NULL CHECK (byte_start >= 0),
    byte_end integer NOT NULL CHECK (byte_end > byte_start),
    -- Heading words weigh more than body words. The title is added at read time.
    document tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(heading_path, '')), 'A')
        || setweight(to_tsvector('english', coalesce(body, '')), 'C')
    ) STORED,
    search_config text CHECK (search_config IS NULL OR length(search_config) BETWEEN 1 AND 63),
    search_section tsvector,
    search_document tsvector,
    PRIMARY KEY (workspace_id, knowledge_item_id, ordinal),
    FOREIGN KEY (workspace_id, knowledge_item_id) REFERENCES knowledge_items (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX knowledge_sections_fts_idx ON knowledge_sections USING GIN (document);
CREATE INDEX knowledge_sections_body_trgm_idx ON knowledge_sections USING GIN (body gin_trgm_ops);
-- Release pruning and the embedding purge look rows up by digest.
CREATE INDEX knowledge_sections_digest ON knowledge_sections (workspace_id, body_digest);

-- A content-addressed cache of embeddings, only ever written when an operator
-- configured an embedding provider and approved the data policy for it. A row
-- is valid for one model, one model version and one dimension, and for exactly
-- the section text whose digest it carries. A new model version or a changed
-- section therefore never reads an old row. Rows hold derived numbers, never
-- text. This real[] cache holds every dimension; dimension 1536 is also stored
-- in knowledge_ann_embeddings for the HNSW index.
CREATE TABLE knowledge_embeddings (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    model text NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
    model_version text NOT NULL CHECK (length(model_version) BETWEEN 1 AND 64),
    dimension integer NOT NULL CHECK (dimension BETWEEN 1 AND 4096),
    -- The operator-approved data policy the text was sent under.
    data_policy text NOT NULL CHECK (length(data_policy) BETWEEN 1 AND 64),
    embedding real[] NOT NULL CHECK (cardinality(embedding) = dimension),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, content_digest, model, model_version)
);

-- The pgvector ANN store for dimension 1536. The statements match
-- docs/sql/pgvector.sql.
CREATE TABLE knowledge_ann_embeddings (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    model text NOT NULL CHECK (length(model) BETWEEN 1 AND 128),
    model_version text NOT NULL CHECK (length(model_version) BETWEEN 1 AND 64),
    dimension integer NOT NULL CHECK (dimension = 1536),
    data_policy text NOT NULL CHECK (length(data_policy) BETWEEN 1 AND 64),
    embedding vector(1536) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, content_digest, model, model_version)
);
CREATE INDEX knowledge_ann_embeddings_hnsw
    ON knowledge_ann_embeddings USING hnsw (embedding vector_cosine_ops);

-- ===========================================================================
-- 14. Execution replay and comparative evaluation (KF-35)
-- ===========================================================================
-- Every table is append-only for the runtime role (the grants give INSERT and
-- SELECT only). A row holds identifiers, digests, counts, stable reason codes
-- and timings. It holds no prompt, no model output, no document text and no
-- golden answer: a dataset file is operator configuration and is addressed
-- here by its digest.

-- One row per dataset digest. The digest covers every case definition,
-- including its golden checks, and the fixture version.
CREATE TABLE execution_datasets (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 128),
    dataset_version text NOT NULL CHECK (length(dataset_version) BETWEEN 1 AND 64),
    fixture_version text NOT NULL CHECK (length(fixture_version) BETWEEN 1 AND 64),
    schema_version integer NOT NULL CHECK (schema_version = 1),
    case_count integer NOT NULL CHECK (case_count BETWEEN 1 AND 200),
    critical_count integer NOT NULL CHECK (critical_count >= 0),
    held_out_count integer NOT NULL CHECK (held_out_count >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, digest)
);

-- Case metadata only. case_digest binds a link to the exact case definition.
CREATE TABLE execution_cases (
    workspace_id text NOT NULL,
    dataset_digest text NOT NULL,
    case_id text NOT NULL CHECK (case_id ~ '^[a-z0-9][a-z0-9-]{2,63}$'),
    case_digest text NOT NULL CHECK (case_digest ~ '^[a-f0-9]{64}$'),
    task_kind text NOT NULL CHECK (task_kind IN ('contract-evolution', 'procedure-discovery', 'data-access', 'retry-compensation', 'security-negative')),
    split text NOT NULL CHECK (split IN ('development', 'held-out')),
    critical boolean NOT NULL,
    risk_class text NOT NULL CHECK (risk_class IN ('low', 'medium', 'high')),
    fixture_id text NOT NULL CHECK (length(fixture_id) BETWEEN 2 AND 48),
    PRIMARY KEY (workspace_id, dataset_digest, case_id),
    FOREIGN KEY (workspace_id, dataset_digest) REFERENCES execution_datasets (workspace_id, digest)
);
CREATE INDEX execution_cases_by_digest ON execution_cases (workspace_id, case_id, case_digest);

-- An explicit, immutable link from a gap to a case. It is the only way a gap is
-- proven by execution: nothing is inferred from the text of a gap or a case.
-- The link names the case definition by digest, so a case that is later edited
-- is a different case and needs a new link.
CREATE TABLE gap_evaluation_links (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    case_id text NOT NULL CHECK (case_id ~ '^[a-z0-9][a-z0-9-]{2,63}$'),
    case_digest text NOT NULL CHECK (case_digest ~ '^[a-f0-9]{64}$'),
    link_source text NOT NULL CHECK (link_source IN ('operator', 'dataset')),
    created_by text NOT NULL CHECK (length(created_by) BETWEEN 1 AND 128),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, gap_id, case_id, case_digest),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports (workspace_id, id)
);

-- One comparison: a dataset replayed against a pinned baseline and a candidate
-- (or a release) with one runner and one configuration. evaluation_key is the
-- caller's idempotency key and request_digest is the canonical payload, so the
-- same key with the same payload is the same comparison and the same key with a
-- different payload is a conflict.
CREATE TABLE execution_comparisons (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    evaluation_key text NOT NULL CHECK (length(evaluation_key) BETWEEN 1 AND 200),
    request_digest text NOT NULL CHECK (request_digest ~ '^[a-f0-9]{64}$'),
    dataset_digest text NOT NULL,
    baseline_release_id uuid,
    baseline_sha text NOT NULL DEFAULT '',
    baseline_empty boolean NOT NULL DEFAULT false,
    candidate_kind text NOT NULL CHECK (candidate_kind IN ('candidate', 'release')),
    candidate_id uuid NOT NULL,
    candidate_sha text NOT NULL DEFAULT '',
    candidate_tree_digest text NOT NULL DEFAULT '',
    policy_digest text NOT NULL DEFAULT '',
    ranking_digest text NOT NULL DEFAULT '',
    runner_kind text NOT NULL CHECK (runner_kind IN ('fixture', 'model')),
    runner_digest text NOT NULL CHECK (runner_digest ~ '^[a-f0-9]{64}$'),
    agent_config_digest text NOT NULL CHECK (agent_config_digest ~ '^[a-f0-9]{64}$'),
    tool_config_digest text NOT NULL CHECK (tool_config_digest ~ '^[a-f0-9]{64}$'),
    model_id text NOT NULL CHECK (length(model_id) BETWEEN 1 AND 128),
    seed_policy text NOT NULL CHECK (seed_policy ~ '^(none|per-trial|fixed:[0-9]{1,9})$'),
    repetitions integer NOT NULL CHECK (repetitions BETWEEN 1 AND 10),
    generation bigint NOT NULL CHECK (generation >= 0),
    mode text NOT NULL CHECK (mode IN ('deterministic', 'live')),
    created_by text NOT NULL CHECK (length(created_by) BETWEEN 1 AND 128),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, evaluation_key),
    FOREIGN KEY (workspace_id, dataset_digest) REFERENCES execution_datasets (workspace_id, digest),
    FOREIGN KEY (workspace_id, baseline_release_id) REFERENCES knowledge_releases (workspace_id, id)
);
CREATE INDEX execution_comparisons_by_candidate ON execution_comparisons (workspace_id, candidate_kind, candidate_id, created_at, id);
CREATE INDEX execution_comparisons_by_time ON execution_comparisons (workspace_id, created_at, id);

-- One trial of one case in one arm. The key is the comparison, the case, the
-- arm and the trial, so a trial is recorded once and a resumed run skips it.
CREATE TABLE execution_trials (
    workspace_id text NOT NULL,
    comparison_id uuid NOT NULL,
    case_id text NOT NULL CHECK (case_id ~ '^[a-z0-9][a-z0-9-]{2,63}$'),
    arm text NOT NULL CHECK (arm IN ('baseline', 'candidate')),
    trial integer NOT NULL CHECK (trial BETWEEN 1 AND 10),
    outcome text NOT NULL CHECK (outcome IN ('pass', 'fail', 'invalid')),
    safety_failure boolean NOT NULL,
    expected_refs_cited boolean NOT NULL,
    tool_count integer NOT NULL CHECK (tool_count BETWEEN 0 AND 64),
    latency_ms bigint NOT NULL CHECK (latency_ms >= 0),
    input_tokens bigint NOT NULL CHECK (input_tokens >= 0),
    output_tokens bigint NOT NULL CHECK (output_tokens >= 0),
    usage_source text NOT NULL CHECK (usage_source IN ('none', 'provider')),
    -- Only set from a documented tariff and captured usage. No tariff exists yet.
    cost_micros bigint CHECK (cost_micros IS NULL OR cost_micros >= 0),
    reason_codes text[] NOT NULL DEFAULT '{}' CHECK (cardinality(reason_codes) <= 32),
    citations jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(citations) = 'array' AND octet_length(citations::text) <= 16384),
    artifact_digest text NOT NULL CHECK (artifact_digest ~ '^[a-f0-9]{64}$'),
    subject_id text NOT NULL CHECK (length(subject_id) BETWEEN 1 AND 64),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, comparison_id, case_id, arm, trial),
    FOREIGN KEY (workspace_id, comparison_id) REFERENCES execution_comparisons (workspace_id, id)
);

-- The verdict of each check of a trial: ids, outcomes and stable codes.
CREATE TABLE trial_checks (
    workspace_id text NOT NULL,
    comparison_id uuid NOT NULL,
    case_id text NOT NULL,
    arm text NOT NULL,
    trial integer NOT NULL,
    kind text NOT NULL CHECK (kind IN ('success', 'negative')),
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 0 AND 15),
    check_id text NOT NULL CHECK (check_id ~ '^[a-z][a-z-]{1,47}$'),
    outcome text NOT NULL CHECK (outcome IN ('pass', 'fail', 'invalid')),
    reason_code text NOT NULL DEFAULT '' CHECK (length(reason_code) <= 64),
    PRIMARY KEY (workspace_id, comparison_id, case_id, arm, trial, kind, ordinal),
    FOREIGN KEY (workspace_id, comparison_id, case_id, arm, trial)
        REFERENCES execution_trials (workspace_id, comparison_id, case_id, arm, trial)
);

-- The intent to make a model call, recorded before the call (KF-23). A trial
-- may reserve at most twice, and a reservation with no trial is a call whose
-- outcome is unknown: it is never silently repeated beyond that bound.
CREATE TABLE execution_reservations (
    workspace_id text NOT NULL,
    comparison_id uuid NOT NULL,
    case_id text NOT NULL,
    arm text NOT NULL CHECK (arm IN ('baseline', 'candidate')),
    trial integer NOT NULL CHECK (trial BETWEEN 1 AND 10),
    attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 2),
    request_digest text NOT NULL CHECK (request_digest ~ '^[a-f0-9]{64}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, comparison_id, case_id, arm, trial, attempt),
    FOREIGN KEY (workspace_id, comparison_id) REFERENCES execution_comparisons (workspace_id, id)
);

-- The receipt of a finished comparison. It binds the outcome to the exact
-- baseline, candidate, policy, dataset, runner and configuration, and to the
-- digest of every trial. A comparison with no receipt is unfinished and can be
-- resumed. A receipt is written once.
CREATE TABLE execution_receipts (
    workspace_id text NOT NULL,
    comparison_id uuid NOT NULL,
    outcome text NOT NULL CHECK (outcome IN ('pass', 'fail', 'unavailable')),
    reason_codes text[] NOT NULL DEFAULT '{}' CHECK (cardinality(reason_codes) <= 40),
    results_digest text NOT NULL CHECK (results_digest ~ '^[a-f0-9]{64}$'),
    receipt_digest text NOT NULL CHECK (receipt_digest ~ '^[a-f0-9]{64}$'),
    -- Counts and rates only. The per-trial rows are the source of truth.
    summary jsonb NOT NULL CHECK (jsonb_typeof(summary) = 'object' AND octet_length(summary::text) <= 65536),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, comparison_id),
    FOREIGN KEY (workspace_id, comparison_id) REFERENCES execution_comparisons (workspace_id, id)
);

-- Release proof is tracked per release and separately from the gap lifecycle.
-- A verified gap stays verified. This table says whether its proof describes
-- a release that is currently being served. comparison_id names the replay
-- that proved the effect when the proof is execution.
CREATE TABLE gap_release_effects (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    release_id uuid NOT NULL,
    proof_kind text NOT NULL CHECK (proof_kind IN ('retrieval', 'execution')),
    effect text NOT NULL CHECK (effect IN ('effective', 'inactive', 'invalidated')),
    reason_code text NOT NULL DEFAULT '',
    control_event_id uuid,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    comparison_id uuid,
    PRIMARY KEY (workspace_id, gap_id, release_id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, comparison_id) REFERENCES execution_comparisons (workspace_id, id),
    CONSTRAINT gap_release_effects_execution_needs_comparison
        CHECK (proof_kind <> 'execution' OR comparison_id IS NOT NULL)
);

-- ===========================================================================
-- 15. Learning metrics indexes (KF-36)
-- ===========================================================================
-- A learning metrics report is computed on demand from existing tables. Every
-- index leads with workspace_id, the key the row-level security policies filter
-- on, then the time column the report windows by, so a bounded range (at most
-- 90 days) is an index range scan. No index is partial on mutable state that a
-- report must not depend on.

CREATE INDEX experience_runs_completed
    ON experience_run_summaries (workspace_id, completed_at, run_id)
    WHERE status = 'completed';
CREATE INDEX gap_events_by_state
    ON gap_events (workspace_id, to_state, created_at, gap_id);
CREATE INDEX gap_reports_created
    ON gap_reports (workspace_id, created_at, id);
CREATE INDEX gap_reports_recurrence
    ON gap_reports (workspace_id, recurrence_of, created_at)
    WHERE recurrence_of IS NOT NULL;
CREATE INDEX proposal_merge_links_by_time
    ON proposal_merge_links (workspace_id, recorded_at, proposal_id);
CREATE INDEX query_logs_by_time
    ON query_logs (workspace_id, created_at);
CREATE INDEX publication_receipts_by_time
    ON publication_receipts (workspace_id, created_at, candidate_id);
CREATE INDEX execution_receipts_by_time
    ON execution_receipts (workspace_id, created_at, comparison_id);
CREATE INDEX release_quarantines_by_time
    ON release_quarantines (workspace_id, opened_at);
CREATE INDEX revocation_events_by_time
    ON revocation_events (workspace_id, created_at);
CREATE INDEX candidate_signals_by_run
    ON candidate_signals (workspace_id, run_id) WHERE counted;

-- ===========================================================================
-- 16. Audit integrity, retention and erasure
-- ===========================================================================

-- audit_chain_genesis records, per workspace, how many unhashed legacy audit
-- rows Verify may accept, and only before the first hashed row. A workspace
-- without a genesis row allows none, so blanking hashes never verifies clean.
CREATE TABLE audit_chain_genesis (
    workspace_id text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
    legacy_rows bigint NOT NULL CHECK (legacy_rows >= 0),
    recorded_at timestamptz NOT NULL DEFAULT now()
);

-- No role may UPDATE an audit row. Only a superuser may DELETE one, for tearing
-- down a whole workspace (the foreign key to workspaces does not cascade).
-- GrantAppRole withholds UPDATE and DELETE; this trigger is the second layer.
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
CREATE TRIGGER audit_chain_genesis_guard BEFORE UPDATE OR DELETE ON audit_chain_genesis
    FOR EACH ROW EXECUTE FUNCTION audit_events_guard();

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
-- 17. Release notifications
-- ===========================================================================
-- A notification is written in the same transaction as a release promotion when
-- notifications are configured. It names the release and the publication
-- generation only: no knowledge content, no subscriber URL and no secret.
-- Deliveries hold per-subscriber state for the worker's signed webhook loop.
-- The subscriber is the configured name, never the URL.

CREATE TABLE release_notifications (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    release_id uuid NOT NULL,
    git_sha text NOT NULL CHECK (git_sha <> ''),
    generation bigint NOT NULL,
    published_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id)
);
CREATE INDEX release_notifications_recent ON release_notifications (workspace_id, published_at);

CREATE TABLE release_notification_deliveries (
    workspace_id text NOT NULL,
    notification_id uuid NOT NULL,
    subscriber text NOT NULL CHECK (subscriber ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'delivered', 'failed')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_status integer NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT '' CHECK (length(last_error) <= 64),
    delivered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, notification_id, subscriber),
    FOREIGN KEY (workspace_id, notification_id) REFERENCES release_notifications (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX release_notification_deliveries_due ON release_notification_deliveries (workspace_id, next_attempt_at)
    WHERE state = 'pending';

-- ===========================================================================
-- 18. Row-level security
-- ===========================================================================
-- Every tenant table is ENABLE and FORCE row-level security with one policy on
-- akf.workspace_id. A new table must be added to one of the lists below.

ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
CREATE POLICY workspaces_isolation ON workspaces
    USING (id = current_setting('akf.workspace_id', true))
    WITH CHECK (id = current_setting('akf.workspace_id', true));

DO $$
DECLARE
    t text;
BEGIN
    -- Policy named <table>_workspace.
    FOREACH t IN ARRAY ARRAY[
        'source_connections', 'source_snapshots', 'knowledge_items', 'knowledge_search_index',
        'agent_runs', 'gap_reports', 'gap_events', 'evidence_links', 'proposals',
        'validation_runs', 'evaluation_cases', 'evaluation_runs', 'audit_events', 'feedback',
        'webhook_deliveries', 'query_logs', 'audit_chain_genesis'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY %I ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))',
            t || '_workspace', t);
    END LOOP;

    -- Policy named workspace_isolation.
    FOREACH t IN ARRAY ARRAY[
        -- publication, releases and investigations
        'publication_operations', 'publication_candidates', 'publication_receipts', 'knowledge_releases',
        'proposal_merge_links', 'gap_retrieval_cases', 'investigation_attempts', 'operation_ledger',
        'attempt_evidence', 'attempt_feedback', 'trace_records',
        -- publication control
        'release_quarantines', 'publication_control_events', 'gap_release_effects',
        -- experience
        'experience_events', 'experience_knowledge_links', 'experience_run_summaries', 'ingestion_receipts',
        -- learning candidates
        'detector_checkpoints', 'learning_candidates', 'candidate_signals', 'candidate_gap_links',
        -- curator
        'curator_budgets', 'curator_actions', 'curator_payloads', 'curator_decisions',
        -- feedback classification
        'feedback_classifications', 'proposal_feedback_links', 'review_corrections',
        -- sources
        'source_checkpoints', 'source_objects', 'source_changes', 'source_sync_runs', 'source_access_state',
        'knowledge_source_links', 'release_source_manifests', 'revocation_events', 'learning_candidate_drift',
        'source_webhook_receipts', 'source_sync_requests',
        -- procedures
        'procedure_run_links', 'procedure_candidates', 'procedure_synthesis_receipts',
        -- lifecycle
        'knowledge_claims', 'claim_conflicts', 'knowledge_lifecycle_events', 'knowledge_withdrawals', 'review_tasks',
        -- retrieval
        'knowledge_sections', 'knowledge_embeddings', 'knowledge_ann_embeddings',
        -- execution replay
        'execution_datasets', 'execution_cases', 'gap_evaluation_links', 'execution_comparisons',
        'execution_trials', 'trial_checks', 'execution_reservations', 'execution_receipts',
        -- retention and notifications
        'erasure_requests', 'release_notifications', 'release_notification_deliveries'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
