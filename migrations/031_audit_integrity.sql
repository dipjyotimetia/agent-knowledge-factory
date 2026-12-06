-- Audit chain integrity and read attribution.
--
-- 1. Versioned, optionally keyed audit hashes. Existing rows keep version 1
--    (the column default fills them without firing row triggers). Version 2
--    rows name their HMAC key id, or '' for unkeyed SHA-256.
-- 2. audit_chain_genesis records, per workspace, how many unhashed legacy
--    rows (written before migration 003) existed when hashing became strict.
--    Verify allows at most that many unhashed rows, and only before the first
--    hashed row. A workspace without a genesis row allows none, so blanking
--    hashes never verifies clean.
-- 3. No role may UPDATE an audit row. Only a superuser may DELETE one, for
--    tearing down a whole workspace (the foreign key to workspaces does not
--    cascade). The operator role loses the exemption migration 030 gave it.
-- 4. query_logs attributes each read to the authenticated actor and records
--    the returned item URIs (bounded), never item text.

ALTER TABLE audit_events
    ADD COLUMN hash_version smallint NOT NULL DEFAULT 1,
    ADD COLUMN hash_key_id text NOT NULL DEFAULT '';
ALTER TABLE audit_events
    ADD CONSTRAINT audit_events_hash_version_check CHECK (hash_version IN (1, 2)),
    ADD CONSTRAINT audit_events_hash_key_check CHECK (
        hash_key_id = '' OR (hash_version = 2 AND hash_key_id ~ '^[a-z0-9][a-z0-9._-]{0,31}$'));

CREATE TABLE audit_chain_genesis (
    workspace_id text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
    legacy_rows bigint NOT NULL CHECK (legacy_rows >= 0),
    recorded_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE audit_chain_genesis ENABLE ROW LEVEL SECURITY;
ALTER TABLE audit_chain_genesis FORCE ROW LEVEL SECURITY;
CREATE POLICY audit_chain_genesis_workspace ON audit_chain_genesis
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));

-- Lift FORCE for the owner inside this migration transaction so every
-- workspace is counted.
ALTER TABLE workspaces NO FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_events NO FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_chain_genesis NO FORCE ROW LEVEL SECURITY;
INSERT INTO audit_chain_genesis (workspace_id, legacy_rows)
    SELECT w.id, (SELECT count(*) FROM audit_events a
                  WHERE a.workspace_id = w.id AND a.chain_seq = 0 AND a.event_hash = '' AND a.prev_hash = '')
    FROM workspaces w;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_events FORCE ROW LEVEL SECURITY;
ALTER TABLE audit_chain_genesis FORCE ROW LEVEL SECURITY;

CREATE OR REPLACE FUNCTION audit_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'audit records are immutable' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER audit_chain_genesis_guard BEFORE UPDATE OR DELETE ON audit_chain_genesis
    FOR EACH ROW EXECUTE FUNCTION audit_events_guard();

ALTER TABLE query_logs
    ADD COLUMN operation text NOT NULL DEFAULT 'search' CHECK (operation IN ('search', 'get', 'context')),
    ADD COLUMN actor text NOT NULL DEFAULT '' CHECK (length(actor) <= 256),
    ADD COLUMN actor_role text NOT NULL DEFAULT '' CHECK (length(actor_role) <= 32),
    ADD COLUMN client text NOT NULL DEFAULT '' CHECK (length(client) <= 32),
    ADD COLUMN item_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(item_uris) <= 64);
