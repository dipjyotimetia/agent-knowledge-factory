-- KF-35 agent execution replay and comparative evaluation.
--
-- Additive. Nothing here rewrites an earlier migration, changes what a release
-- serves or touches a gap that is already verified. Existing verified gaps keep
-- the proof they have: retrieval proof stays retrieval proof, and legacy
-- verification stays legacy-unverified. They are never relabelled as execution
-- proof, because no execution replay was run for them.
--
-- Every table is append-only for the runtime role (the grants give INSERT and
-- SELECT only) and workspace-scoped under row-level security. A row holds
-- identifiers, digests, counts, stable reason codes and timings. It holds no
-- prompt, no model output, no document text and no golden answer: a dataset
-- file is operator configuration and is addressed here by its digest.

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

-- A gap verified by execution has its own proof kind. The two existing values
-- are unchanged, so no earlier gap changes meaning.
ALTER TABLE gap_reports DROP CONSTRAINT gap_reports_proof_kind_check;
ALTER TABLE gap_reports ADD CONSTRAINT gap_reports_proof_kind_check
    CHECK (proof_kind IN ('legacy-unverified', 'retrieval', 'execution'));
ALTER TABLE gap_release_effects DROP CONSTRAINT gap_release_effects_proof_kind_check;
ALTER TABLE gap_release_effects ADD CONSTRAINT gap_release_effects_proof_kind_check
    CHECK (proof_kind IN ('retrieval', 'execution'));
-- The comparison that proved a release effect, when the proof is execution.
ALTER TABLE gap_release_effects ADD COLUMN comparison_id uuid;
ALTER TABLE gap_release_effects ADD FOREIGN KEY (workspace_id, comparison_id)
    REFERENCES execution_comparisons (workspace_id, id);
ALTER TABLE gap_release_effects ADD CONSTRAINT gap_release_effects_execution_needs_comparison
    CHECK (proof_kind <> 'execution' OR comparison_id IS NOT NULL);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['execution_datasets', 'execution_cases', 'gap_evaluation_links', 'execution_comparisons',
                             'execution_trials', 'trial_checks', 'execution_reservations', 'execution_receipts']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
