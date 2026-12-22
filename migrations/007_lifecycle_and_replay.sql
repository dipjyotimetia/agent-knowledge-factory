-- Knowledge lifecycle, claim authority, conflict resolution, and agent execution
-- replay.

-- ===========================================================================
-- Knowledge lifecycle, claim authority and conflict resolution
-- ===========================================================================

-- The digest an item's text is withdrawn and remediated by. It covers the text
-- an agent can read, so a remediation that changes the guidance is visible and
-- a rewritten metadata block alone is not.
CREATE FUNCTION knowledge_content_digest(title text, description text, body text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
    SELECT encode(sha256(convert_to(coalesce(title, '') || E'\n' || coalesce(description, '') || E'\n' || coalesce(body, ''), 'UTF8')), 'hex')
$$;

-- One row per claim an item of a release makes. The id is derived from the
-- item, the claim identity, the value and the content digest, so it is the same
-- in every release that carries the same text. Authority is assigned by the
-- server from the workspace's authority policy and the item's registered
-- sources. It is never read from the document.
CREATE TABLE knowledge_claims (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    identity_key text NOT NULL CHECK (identity_key ~ '^[a-f0-9]{64}$'),
    domain text NOT NULL DEFAULT '' CHECK (length(domain) <= 128),
    entity text NOT NULL CHECK (length(entity) BETWEEN 1 AND 500),
    predicate text NOT NULL CHECK (predicate ~ '^[a-z][a-z0-9._-]{0,63}$'),
    normalized_value text NOT NULL CHECK (length(normalized_value) BETWEEN 1 AND 200),
    scope text NOT NULL DEFAULT '' CHECK (length(scope) <= 128),
    valid_from timestamptz,
    valid_until timestamptz,
    -- Byte ranges of the exact quote in the item, as digest:start-end. No text.
    source_span_ids text[] NOT NULL DEFAULT '{}' CHECK (cardinality(source_span_ids) <= 8),
    origin text NOT NULL CHECK (origin IN ('contract', 'pattern', 'declared', 'model')),
    authority_rank integer NOT NULL DEFAULT 0 CHECK (authority_rank >= 0),
    authority_rule text NOT NULL DEFAULT '' CHECK (authority_rule ~ '^[a-z0-9][a-z0-9_.-]{0,62}$' OR authority_rule = ''),
    authority_source text NOT NULL DEFAULT '' CHECK (length(authority_source) <= 63),
    snapshot_digest text NOT NULL DEFAULT '' CHECK (snapshot_digest ~ '^[a-f0-9]{0,64}$'),
    content_digest text NOT NULL CHECK (content_digest ~ '^[a-f0-9]{64}$'),
    policy_version text NOT NULL CHECK (length(policy_version) BETWEEN 1 AND 64),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK (valid_until IS NULL OR valid_from IS NULL OR valid_until > valid_from),
    -- A model proposal is a lead. It never carries rank.
    CHECK (origin <> 'model' OR authority_rank = 0)
);
CREATE INDEX knowledge_claims_identity ON knowledge_claims (workspace_id, release_id, identity_key);
CREATE INDEX knowledge_claims_uri ON knowledge_claims (workspace_id, release_id, knowledge_uri);

-- A conflict is one distinct disagreement. The signature is a digest over the
-- claim identity and the claim ids, which themselves commit to the content, so
-- it is stable across scans and releases while the disagreement is unchanged.
-- A scan upserts on it, which makes repeated and concurrent scans idempotent.
CREATE TABLE claim_conflicts (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    signature text NOT NULL CHECK (signature ~ '^[a-f0-9]{64}$'),
    identity_key text NOT NULL CHECK (identity_key ~ '^[a-f0-9]{64}$'),
    domain text NOT NULL DEFAULT '' CHECK (length(domain) <= 128),
    entity text NOT NULL CHECK (length(entity) BETWEEN 1 AND 500),
    predicate text NOT NULL CHECK (predicate ~ '^[a-z][a-z0-9._-]{0,63}$'),
    scope text NOT NULL DEFAULT '' CHECK (length(scope) <= 128),
    status text NOT NULL CHECK (status IN ('open', 'acknowledged', 'resolved')),
    -- escalated: no explicit precedence decides it, so the owner decides.
    -- correction-candidate: configured precedence names the authoritative
    -- claim and a reviewed correction of the other is proposed.
    resolution text NOT NULL CHECK (resolution IN ('escalated', 'correction-candidate')),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{1,47}$'),
    claim_ids uuid[] NOT NULL CHECK (cardinality(claim_ids) BETWEEN 2 AND 16),
    knowledge_uris text[] NOT NULL CHECK (cardinality(knowledge_uris) BETWEEN 1 AND 16),
    preferred_claim_id uuid,
    target_uris text[] NOT NULL DEFAULT '{}' CHECK (cardinality(target_uris) <= 16),
    owners text[] NOT NULL DEFAULT '{}' CHECK (cardinality(owners) <= 16),
    policy_version text NOT NULL CHECK (length(policy_version) BETWEEN 1 AND 64),
    first_release_id uuid NOT NULL,
    last_release_id uuid NOT NULL,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    reopened integer NOT NULL DEFAULT 0 CHECK (reopened >= 0),
    acknowledged_by text,
    acknowledged_at timestamptz,
    resolved_at timestamptz,
    resolved_by text,
    resolved_reason text CHECK (resolved_reason IS NULL OR resolved_reason ~ '^[a-z][a-z0-9-]{1,47}$'),
    resolved_release_id uuid,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, signature),
    FOREIGN KEY (workspace_id, first_release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, last_release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK ((status = 'resolved') = (resolved_at IS NOT NULL AND resolved_reason IS NOT NULL)),
    CHECK ((resolution = 'correction-candidate') = (preferred_claim_id IS NOT NULL))
);
CREATE INDEX claim_conflicts_status ON claim_conflicts (workspace_id, status, first_seen_at, id);

-- Append-only record of lifecycle transitions. It holds reason codes, URIs and
-- release and generation numbers, never item text or source content.
CREATE TABLE knowledge_lifecycle_events (
    workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    event_kind text NOT NULL CHECK (event_kind IN ('review-due', 'review-overdue', 'expired', 'not-yet-valid', 'withdrawn', 'reinstated',
        'source-withdrawn', 'conflict-opened', 'conflict-acknowledged', 'conflict-resolved', 'review-task-closed')),
    from_state text NOT NULL DEFAULT '' CHECK (from_state ~ '^[a-z-]{0,32}$'),
    to_state text NOT NULL CHECK (to_state ~ '^[a-z-]{1,32}$'),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{1,47}$'),
    actor text NOT NULL CHECK (actor <> ''),
    release_id uuid,
    source_id text,
    policy_version text NOT NULL DEFAULT '' CHECK (length(policy_version) <= 64),
    generation bigint,
    -- A scheduler or scan that repeats an observation uses the same key, so the
    -- event is written once.
    dedupe_key text CHECK (dedupe_key IS NULL OR length(dedupe_key) <= 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id)
);
CREATE INDEX knowledge_lifecycle_events_order ON knowledge_lifecycle_events (workspace_id, seq);
CREATE INDEX knowledge_lifecycle_events_uri ON knowledge_lifecycle_events (workspace_id, knowledge_uri, seq);
CREATE UNIQUE INDEX knowledge_lifecycle_events_dedupe ON knowledge_lifecycle_events (workspace_id, dedupe_key) WHERE dedupe_key IS NOT NULL;

CREATE FUNCTION knowledge_lifecycle_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'knowledge lifecycle events are append-only' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER knowledge_lifecycle_events_guard BEFORE UPDATE OR DELETE ON knowledge_lifecycle_events
    FOR EACH ROW EXECUTE FUNCTION knowledge_lifecycle_events_guard();

-- The deny overlay. An active row denies the URI in every release and every
-- historical read, whatever the item's own status says. Only the operator
-- role inserts one. The runtime role may only lift it, and only by naming the
-- release that remediated it. A row is never deleted and never edited
-- otherwise, so the history of who withdrew what and when is retained.
CREATE TABLE knowledge_withdrawals (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    source_id text,
    -- The active release when the item was withdrawn.
    release_id uuid,
    -- knowledge_content_digest of the withdrawn text. Empty means it could not
    -- be identified, and then no promotion lifts the withdrawal.
    content_digest text NOT NULL DEFAULT '' CHECK (content_digest ~ '^[a-f0-9]{0,64}$'),
    active boolean NOT NULL DEFAULT true,
    withdrawn_by text NOT NULL CHECK (withdrawn_by <> ''),
    withdrawn_at timestamptz NOT NULL DEFAULT now(),
    generation_after bigint NOT NULL,
    lifted_at timestamptz,
    lifted_release_id uuid,
    lift_reason text CHECK (lift_reason IS NULL OR lift_reason ~ '^[a-z][a-z0-9-]{2,47}$'),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, lifted_release_id) REFERENCES knowledge_releases (workspace_id, id),
    CHECK (active = (lifted_at IS NULL)),
    CHECK ((lifted_at IS NULL) = (lifted_release_id IS NULL)),
    CHECK ((lifted_at IS NULL) = (lift_reason IS NULL))
);
CREATE UNIQUE INDEX knowledge_withdrawals_active ON knowledge_withdrawals (workspace_id, knowledge_uri) WHERE active;
CREATE INDEX knowledge_withdrawals_uri ON knowledge_withdrawals (workspace_id, knowledge_uri, withdrawn_at);
CREATE INDEX knowledge_withdrawals_digest ON knowledge_withdrawals (workspace_id, content_digest) WHERE content_digest <> '';

CREATE FUNCTION knowledge_withdrawals_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'knowledge withdrawals are retained' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NOT akf_is_operator() THEN
            RAISE EXCEPTION 'withdrawing knowledge requires the operator role' USING ERRCODE = '42501';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT (OLD.active AND NOT NEW.active AND NEW.lifted_release_id IS NOT NULL
        AND (OLD.workspace_id, OLD.id, OLD.knowledge_uri, OLD.reason_code, OLD.source_id, OLD.release_id, OLD.content_digest, OLD.withdrawn_by,
             OLD.withdrawn_at, OLD.generation_after)
        IS NOT DISTINCT FROM
            (NEW.workspace_id, NEW.id, NEW.knowledge_uri, NEW.reason_code, NEW.source_id, NEW.release_id, NEW.content_digest, NEW.withdrawn_by,
             NEW.withdrawn_at, NEW.generation_after)) THEN
        RAISE EXCEPTION 'a withdrawal can only be lifted by a remediation release' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER knowledge_withdrawals_guard BEFORE INSERT OR UPDATE OR DELETE ON knowledge_withdrawals
    FOR EACH ROW EXECUTE FUNCTION knowledge_withdrawals_guard();

-- Review work a person owes before guidance goes stale, and the escalation of
-- a conflict that no configured precedence decides. A task closes only when a
-- release shows the review happened, or the item is gone. It records no text.
CREATE TABLE review_tasks (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    kind text NOT NULL CHECK (kind IN ('review-due', 'conflict')),
    state text NOT NULL CHECK (state IN ('open', 'acknowledged', 'closed')),
    due_at timestamptz NOT NULL,
    owner text NOT NULL DEFAULT '' CHECK (length(owner) <= 128),
    release_id uuid,
    conflict_id uuid,
    dedupe_key text NOT NULL CHECK (length(dedupe_key) BETWEEN 1 AND 200),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    acknowledged_by text,
    acknowledged_at timestamptz,
    closed_at timestamptz,
    close_reason text CHECK (close_reason IS NULL OR close_reason ~ '^[a-z][a-z0-9-]{1,47}$'),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, dedupe_key),
    FOREIGN KEY (workspace_id, conflict_id) REFERENCES claim_conflicts (workspace_id, id),
    CHECK ((state = 'closed') = (closed_at IS NOT NULL AND close_reason IS NOT NULL))
);
CREATE INDEX review_tasks_open ON review_tasks (workspace_id, state, due_at, id);

-- Whether an item may be served, from its stored lifecycle block. It is a pure
-- function of the stored metadata and the clock the caller passes, so every read
-- path asks the same question. An item without a block is served. A block it
-- cannot read, a scope narrower than the workspace, an interval that has not
-- started or has ended all deny. The serve window is computed when the release
-- is indexed, from the item's validity, review date and the stale policy.
CREATE FUNCTION knowledge_lifecycle_ok(meta jsonb, at timestamptz) RETURNS boolean
LANGUAGE plpgsql STABLE AS $$
DECLARE
    block jsonb := meta -> 'lifecycle';
    lo timestamptz;
    hi timestamptz;
BEGIN
    IF block IS NULL THEN
        RETURN true;
    END IF;
    IF jsonb_typeof(block) <> 'object' THEN
        RETURN false;
    END IF;
    IF coalesce(block ->> 'scope', 'workspace') <> 'workspace' THEN
        RETURN false;
    END IF;
    IF block ->> 'serve_from' IS NOT NULL THEN
        lo := (block ->> 'serve_from')::timestamptz;
        IF at < lo THEN
            RETURN false;
        END IF;
    END IF;
    IF block ->> 'serve_until' IS NOT NULL THEN
        hi := (block ->> 'serve_until')::timestamptz;
        IF at >= hi THEN
            RETURN false;
        END IF;
    END IF;
    RETURN true;
EXCEPTION WHEN others THEN
    RETURN false;
END $$;

-- Whether an operator withdrawal denies the URI. strict is false only for a
-- private candidate read, where an unchanged withdrawn text stays denied and a
-- changed text can be read so the remediation can be evaluated. Active or
-- lifted, a withdrawal denies the exact text it was raised against in every
-- read and at any URI: a rollback to an older release, a commit that restores
-- the text, a rename or a new URI prefix does not serve it again. The digest
-- is computed only when the workspace has a withdrawal that carries one.
CREATE FUNCTION knowledge_withdrawn(ws text, uri text, title text, description text, body text, strict boolean) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM knowledge_withdrawals w
        WHERE w.workspace_id = ws AND w.knowledge_uri = uri
          AND w.active AND (strict OR w.content_digest = ''))
      OR (EXISTS (SELECT 1 FROM knowledge_withdrawals w WHERE w.workspace_id = ws AND w.content_digest <> '')
          AND EXISTS (
            SELECT 1 FROM knowledge_withdrawals w
            WHERE w.workspace_id = ws AND w.content_digest <> ''
              AND w.content_digest = knowledge_content_digest(title, description, body)))
$$;

-- ===========================================================================
-- Agent execution replay and comparative evaluation
-- ===========================================================================
-- Every table is append-only for the runtime role (the grants give INSERT and
-- SELECT only). A row holds identifiers, digests, counts, stable reason codes
-- and timings. It holds no prompt, no model output, no document text and no
-- golden answer: a dataset file is operator configuration and is addressed
-- here by its digest.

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

ALTER TABLE gap_release_effects ADD FOREIGN KEY (workspace_id, comparison_id)
    REFERENCES execution_comparisons (workspace_id, id);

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

-- The intent to make a model call, recorded before the call. A trial may
-- reserve at most twice, and a reservation with no trial is a call whose
-- outcome is unknown: it is never silently repeated beyond that bound.
CREATE TABLE execution_reservations (
    workspace_id text NOT NULL,
    comparison_id uuid NOT NULL,
    case_id text NOT NULL,
    arm text NOT NULL CHECK (arm IN ('baseline', 'candidate')),
    trial integer NOT NULL CHECK (trial BETWEEN 1 AND 10),
    -- One reservation per model turn: MaxModelTurns (4) for each of the at most
    -- two runs of a trial.
    attempt integer NOT NULL CHECK (attempt BETWEEN 1 AND 8),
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
CREATE INDEX execution_receipts_by_time ON execution_receipts (workspace_id, created_at, comparison_id);
