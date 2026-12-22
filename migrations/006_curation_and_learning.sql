-- Investigations, the bounded agentic curator, experience ingestion and
-- learning candidates.

-- ===========================================================================
-- Investigations and trace records
-- ===========================================================================

CREATE TABLE investigation_attempts (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    gap_id uuid NOT NULL,
    base_release_id uuid,
    policy_version text NOT NULL,
    state text NOT NULL CHECK (state IN ('queued','running','review','parked','completed','failed','cancelled')),
    started_at timestamptz,
    promoted_at timestamptz,
    review_at timestamptz,
    reminded_at timestamptz,
    evidence_ready boolean NOT NULL DEFAULT false,
    feedback_ready boolean NOT NULL DEFAULT false,
    proposal_id uuid,
    evaluation_receipt_id uuid,
    target_case_ids text[] NOT NULL DEFAULT '{}',
    result text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    ended_at timestamptz,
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
    kind text NOT NULL CHECK (kind IN ('prepare','open','model','pr','escalation')),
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

-- Two attempts may select the same observation. Links, not a unique key,
-- decide whether a proposal may use it.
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
-- Bounded agentic curator
-- ===========================================================================
-- These tables hold budgets, digests, counts and a concise structured decision.
-- None has a column for a raw prompt, hidden reasoning, evidence text or a
-- trace payload. Replay payloads (the validated typed action a restart needs)
-- live in an expiring side table.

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
    method text NOT NULL CHECK (method IN ('extractor', 'model', 'procedure', 'none')),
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
-- Experience ingestion
-- ===========================================================================
-- Experience is a hypothesis input, never evidence. Rows hold sanitised, typed,
-- bounded metadata only. No raw payload, transcript, prompt, completion or tool
-- argument column exists. Application code never UPDATEs experience_events; the
-- app role has no UPDATE privilege on it.

CREATE TABLE experience_events (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    actor_id text NOT NULL CHECK (actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    client_event_id text NOT NULL CHECK (client_event_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    run_id text NOT NULL CHECK (run_id ~ '^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$'),
    schema_version integer NOT NULL CHECK (schema_version = 1),
    event_type text NOT NULL CHECK (event_type IN
        ('run.started', 'knowledge.retrieved', 'knowledge.used', 'tool.completed', 'human.corrected', 'human.flagged', 'run.completed')),
    sequence bigint NOT NULL CHECK (sequence >= 0),
    occurred_at timestamptz NOT NULL,
    received_at timestamptz NOT NULL,
    source text NOT NULL CHECK (source IN ('native', 'otel-json')),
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
    -- An enumerated reason, never text (ADR 0025).
    flag_reason text CHECK (flag_reason IS NULL OR
        flag_reason IN ('frustration', 're_ask', 'knowledge_wrong', 'knowledge_missing')),
    attributes jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(attributes) = 'object' AND pg_column_size(attributes) <= 2048),
    payload_digest text NOT NULL CHECK (payload_digest ~ '^[a-f0-9]{64}$'),
    expires_at timestamptz NOT NULL CHECK (expires_at >= received_at),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, actor_id, client_event_id),
    -- A flag has a reason, and only a flag has one.
    CONSTRAINT experience_events_flag_reason_type_check CHECK ((event_type = 'human.flagged') = (flag_reason IS NOT NULL))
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
-- Learning metrics window runs by the event time of their completion.
CREATE INDEX experience_runs_completed ON experience_run_summaries (workspace_id, completed_at, run_id)
    WHERE status = 'completed';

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
-- Learning candidates, drift and procedure mining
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
        'human-flag', 'repeated-tool-misuse', 'drift', 'procedure-opportunity', 'knowledge-conflict')),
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
-- Learning metrics join the signals of recurring candidates by run.
CREATE INDEX candidate_signals_by_run ON candidate_signals (workspace_id, run_id) WHERE counted;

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

-- Procedure mining. A procedure candidate is a hypothesis that an ordered
-- pattern of allowed tool calls repeatedly passed an independent objective
-- check. Rows hold abstract action shapes: tool names from the trusted
-- allowlist and identifiers of purposes and parameter schemas. No tool
-- argument, tool result, prompt, transcript, run text or correction text
-- column exists.
--
-- One row per run that is proof-bearing for a pattern. The signature is the
-- shared learning_candidates signature. role is how the run counts:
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
