-- Retention, release pruning, legal hold and the erasure ledger.
--
-- 1. A workspace-level legal hold. While it is set, every retention delete is
--    suspended and erasure is refused. Only the operator role may set or clear
--    it; the guard trigger is the database-side layer behind the CLI check.
-- 2. knowledge_releases.pruned_at marks a release whose staged index rows were
--    deleted by retention. A pruned release is refused as a rollback or replay
--    target. The release row, its receipt and its control history are kept.
-- 3. erasure_requests is the ledger of operator erasures. It stores a salted
--    digest of the target and the row keys an erasure removed, never the value,
--    so the ledger can be exported and re-applied after a backup restore.

ALTER TABLE workspaces
    ADD COLUMN legal_hold boolean NOT NULL DEFAULT false,
    ADD COLUMN legal_hold_reason text NOT NULL DEFAULT '' CHECK (legal_hold_reason ~ '^([a-z][a-z0-9-]{2,47})?$'),
    ADD COLUMN legal_hold_actor text NOT NULL DEFAULT '' CHECK (length(legal_hold_actor) <= 128),
    ADD COLUMN legal_hold_at timestamptz;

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

ALTER TABLE knowledge_releases ADD COLUMN pruned_at timestamptz;

-- Release pruning and the embedding purge look rows up by these keys.
CREATE INDEX IF NOT EXISTS knowledge_sections_digest ON knowledge_sections (workspace_id, body_digest);
CREATE INDEX IF NOT EXISTS knowledge_source_links_release ON knowledge_source_links (workspace_id, release_id);
CREATE INDEX IF NOT EXISTS publication_operations_finished ON publication_operations (workspace_id, created_at)
    WHERE state IN ('rejected', 'promoted', 'superseded');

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

ALTER TABLE erasure_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE erasure_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON erasure_requests
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));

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
