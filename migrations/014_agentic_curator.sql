-- KF-28 bounded agentic curator. These tables hold budgets, digests, counts
-- and a concise structured decision. None has a column for a raw prompt,
-- hidden reasoning, evidence text or a trace payload. Replay payloads (the
-- validated typed action a restart needs) live in an expiring side table.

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
-- replay and the edits also live in proposals.edits.
CREATE TABLE curator_decisions (
    workspace_id text NOT NULL,
    attempt_id uuid NOT NULL,
    gap_id uuid NOT NULL,
    schema_version integer NOT NULL CHECK (schema_version >= 1),
    decision text NOT NULL CHECK (decision IN ('update', 'create-skill', 'no-change', 'insufficient-evidence', 'escalate')),
    method text NOT NULL CHECK (method IN ('extractor', 'model', 'legacy-model', 'none')),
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

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['curator_budgets', 'curator_actions', 'curator_payloads', 'curator_decisions']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
