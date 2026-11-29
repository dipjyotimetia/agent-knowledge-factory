-- KF-30 successful procedure mining. A procedure candidate is a hypothesis
-- that an ordered pattern of allowed tool calls repeatedly passed an
-- independent objective check. It is never evidence, never approved knowledge
-- and cannot publish. Rows hold typed identifiers, enumerated reasons, counts
-- and abstract action shapes: tool names from the trusted allowlist and
-- identifiers of purposes and parameter schemas. No tool argument, tool result,
-- prompt, transcript, run text or correction text column exists.
--
-- The shared KF-27 tables (learning_candidates, candidate_signals,
-- detector_checkpoints, candidate_gap_links) already carry the kind
-- 'procedure-opportunity'. This migration adds the procedure-specific records
-- beside them and changes none of them.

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
-- so repeating the derivation changes nothing. Effectiveness is a placeholder
-- until replay evaluation (KF-35) can measure it.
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

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['procedure_run_links', 'procedure_candidates', 'procedure_synthesis_receipts']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;

-- Resolving a counterexample is an operator decision, like dismissing a
-- candidate. The runtime role may insert links and move a run between roles,
-- and may never set or clear a resolution. akf_is_operator() comes from 011.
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

-- The deterministic synthesis of a skill from a procedure candidate is recorded
-- as method 'procedure'. The set of methods stays closed.
ALTER TABLE curator_decisions DROP CONSTRAINT curator_decisions_method_check;
ALTER TABLE curator_decisions ADD CONSTRAINT curator_decisions_method_check
    CHECK (method IN ('extractor', 'model', 'legacy-model', 'procedure', 'none'));
