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

ALTER TABLE scheduled_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE scheduled_jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON scheduled_jobs
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
