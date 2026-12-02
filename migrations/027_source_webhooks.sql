-- Signed source webhooks. A receipt is the payload digest, so a replay of
-- the same body is one sync request. The secret is not stored here. The
-- cursor and the body are not stored here.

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

ALTER TABLE source_connections
    ADD COLUMN webhook_secret_ref text NOT NULL DEFAULT ''
    CHECK (webhook_secret_ref = '' OR webhook_secret_ref ~ '^(env|oauth):[A-Za-z_][A-Za-z0-9_]{0,63}$');

GRANT SELECT, INSERT ON source_webhook_receipts, source_sync_requests TO akf_app;
GRANT UPDATE ON source_sync_requests TO akf_app;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['source_webhook_receipts', 'source_sync_requests']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
