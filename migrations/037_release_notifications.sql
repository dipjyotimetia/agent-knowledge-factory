-- Release notification outbox. A row is written in the same transaction as a
-- release promotion when notifications are configured. It names the release
-- and the publication generation only: no knowledge content, no subscriber
-- URL and no secret. Deliveries hold per-subscriber state for the worker's
-- signed webhook loop. The subscriber is the configured name, never the URL.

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

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['release_notifications', 'release_notification_deliveries']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
