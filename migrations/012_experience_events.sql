-- KF-26 experience ingestion. Experience is a hypothesis input, never evidence.
-- Rows hold sanitised, typed, bounded metadata only. No raw payload, transcript,
-- prompt, completion or tool argument column exists. Application code never
-- UPDATEs experience_events; the app role has no UPDATE privilege on it.

-- Legacy agent_runs rows have no reported outcome. Backfill them as unknown,
-- never success. Nothing infers a result from the absence of an error.
ALTER TABLE agent_runs
    ADD COLUMN outcome text NOT NULL DEFAULT 'unknown'
        CHECK (outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    ADD COLUMN outcome_source text NOT NULL DEFAULT 'none'
        CHECK (outcome_source IN ('none', 'agent_reported', 'independent_check'));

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

ALTER TABLE experience_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE experience_events FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON experience_events
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
ALTER TABLE experience_knowledge_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE experience_knowledge_links FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON experience_knowledge_links
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
ALTER TABLE experience_run_summaries ENABLE ROW LEVEL SECURITY;
ALTER TABLE experience_run_summaries FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON experience_run_summaries
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
ALTER TABLE ingestion_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE ingestion_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY workspace_isolation ON ingestion_receipts
    USING (workspace_id = current_setting('akf.workspace_id', true))
    WITH CHECK (workspace_id = current_setting('akf.workspace_id', true));
