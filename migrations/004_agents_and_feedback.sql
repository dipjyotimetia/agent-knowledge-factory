-- Agent runs, gaps, proposals, evaluation, and the feedback loop on them.

-- ===========================================================================
-- Agent runs, gaps, proposals and evaluation
-- ===========================================================================

-- A run without a reported outcome is unknown, never success. Nothing infers a
-- result from the absence of an error.
CREATE TABLE agent_runs (
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    id TEXT NOT NULL,
    task_kind TEXT NOT NULL,
    trace_ref TEXT,
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
    outcome text NOT NULL DEFAULT 'unknown'
        CHECK (outcome IN ('success', 'failure', 'cancelled', 'unknown')),
    outcome_source text NOT NULL DEFAULT 'none'
        CHECK (outcome_source IN ('none', 'agent_reported', 'independent_check')),
    PRIMARY KEY (workspace_id, id)
);

CREATE TABLE gap_reports (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    agent_id TEXT NOT NULL,
    agent_run_id TEXT,
    task_kind TEXT NOT NULL,
    category TEXT NOT NULL,
    summary TEXT NOT NULL,
    observed TEXT NOT NULL,
    expected TEXT NOT NULL,
    knowledge_refs TEXT[] NOT NULL DEFAULT '{}',
    evidence_refs TEXT[] NOT NULL DEFAULT '{}',
    trace_ref TEXT,
    -- The reporter's optional structured edit ({path, old, new}). Untrusted:
    -- the curator applies it only when pinned evidence grounds it.
    suggested_edit JSONB,
    client_event_id TEXT NOT NULL,
    reported_severity TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    dedupe_signature TEXT NOT NULL,
    failure_signature TEXT NOT NULL,
    canonical_gap_id UUID REFERENCES gap_reports (id),
    source_revision TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- How a verified gap was proven: by retrieval or by execution replay.
    proof_kind text CHECK (proof_kind IN ('retrieval', 'execution')),
    -- A trace reference is an opaque trace record id owned by trace_actor.
    trace_actor text,
    trace_curator boolean NOT NULL DEFAULT false,
    recurrence_of uuid,
    UNIQUE (workspace_id, agent_id, client_event_id),
    CONSTRAINT gap_reports_state_chk CHECK (state IN (
        'new', 'triaged', 'investigating', 'proposal-ready', 'awaiting-review',
        'accepted', 'rejected', 'published', 'verified',
        'duplicate', 'insufficient-evidence', 'cancelled', 'failed'
    )),
    CONSTRAINT gap_reports_workspace_id_unique UNIQUE (workspace_id, id),
    CONSTRAINT gap_trace_authority CHECK (
        (trace_ref IS NULL AND trace_actor IS NULL AND NOT trace_curator)
        OR (trace_ref IS NOT NULL AND trace_ref ~ '^trace:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
            AND trace_actor IS NOT NULL AND trace_actor <> '' AND agent_run_id IS NOT NULL AND agent_run_id <> '')
    ),
    FOREIGN KEY (workspace_id, recurrence_of) REFERENCES gap_reports (workspace_id, id)
);

-- One open investigation per failure signature inside a workspace.
-- Duplicate submissions point at the canonical row and are excluded here.
CREATE UNIQUE INDEX gap_reports_one_open_dedupe
    ON gap_reports (workspace_id, dedupe_signature)
    WHERE canonical_gap_id IS NULL
      AND state IN (
          'new', 'triaged', 'investigating', 'proposal-ready',
          'awaiting-review', 'accepted', 'published'
      );
CREATE INDEX gap_reports_workspace_state_idx ON gap_reports (workspace_id, state);
-- Learning metrics: canonical gaps by creation time, and linked recurrences by
-- the gap they recur.
CREATE INDEX gap_reports_created ON gap_reports (workspace_id, created_at, id);
CREATE INDEX gap_reports_recurrence ON gap_reports (workspace_id, recurrence_of, created_at)
    WHERE recurrence_of IS NOT NULL;

CREATE TABLE gap_events (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_id UUID NOT NULL REFERENCES gap_reports (id),
    from_state TEXT,
    to_state TEXT NOT NULL,
    actor TEXT NOT NULL,
    reason TEXT NOT NULL,
    correlation_id TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX gap_events_gap_idx ON gap_events (workspace_id, gap_id, created_at);
-- Gap lifecycle receipts for learning metrics: first published, verified, rejected.
CREATE INDEX gap_events_by_state ON gap_events (workspace_id, to_state, created_at, gap_id);

CREATE TABLE evidence_links (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_id UUID NOT NULL REFERENCES gap_reports (id),
    snapshot_id UUID REFERENCES source_snapshots (id),
    location TEXT NOT NULL,
    revision TEXT NOT NULL,
    digest TEXT NOT NULL DEFAULT '',
    classification TEXT NOT NULL,
    verification_state TEXT NOT NULL,
    excerpt TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT evidence_links_verification_chk CHECK (verification_state IN (
        'unverified', 'verified', 'rejected', 'forged'
    ))
);

CREATE TABLE proposals (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    gap_ids UUID[] NOT NULL,
    source_revisions JSONB NOT NULL DEFAULT '[]'::jsonb,
    target_paths TEXT[] NOT NULL DEFAULT '{}',
    diff TEXT NOT NULL DEFAULT '',
    edits JSONB NOT NULL DEFAULT '[]'::jsonb,
    claim_evidence_map JSONB NOT NULL DEFAULT '[]'::jsonb,
    conflicts JSONB NOT NULL DEFAULT '[]'::jsonb,
    risk_level TEXT NOT NULL,
    validation_results JSONB NOT NULL DEFAULT '[]'::jsonb,
    evaluation_results JSONB NOT NULL DEFAULT '{}'::jsonb,
    git_pr_url TEXT NOT NULL DEFAULT '',
    git_branch TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    approval_status TEXT NOT NULL,
    decision TEXT NOT NULL,
    model_name TEXT NOT NULL DEFAULT '',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    git_pr_number INTEGER NOT NULL DEFAULT 0,
    forge_repository text,
    forge_installation text,
    forge_base_branch text,
    forge_base_sha text,
    CONSTRAINT proposals_approval_chk CHECK (approval_status IN (
        'draft', 'open', 'changes-requested', 'approved', 'rejected', 'merged'
    )),
    CONSTRAINT proposals_decision_chk CHECK (decision IN (
        'update', 'create-skill', 'no-change', 'escalate', 'insufficient-evidence'
    )),
    CONSTRAINT proposals_workspace_id_unique UNIQUE (workspace_id, id)
);
CREATE UNIQUE INDEX proposal_forge_pr ON proposals (workspace_id, forge_repository, git_pr_number)
    WHERE forge_repository IS NOT NULL AND git_pr_number IS NOT NULL;

CREATE TABLE validation_runs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    proposal_id UUID NOT NULL REFERENCES proposals (id),
    check_name TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('pass', 'fail')),
    details JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE evaluation_cases (
    id TEXT NOT NULL,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    name TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('documentation-gap', 'contradiction', 'negative')),
    task_prompt TEXT NOT NULL,
    retrieval_query TEXT NOT NULL DEFAULT '',
    gold JSONB NOT NULL,
    critical BOOLEAN NOT NULL DEFAULT FALSE,
    expects_change BOOLEAN NOT NULL DEFAULT FALSE,
    PRIMARY KEY (workspace_id, id)
);

-- An evaluation run records the before and after scores of a proposal, and the
-- gate on a knowledge update and on a publish.
CREATE TABLE evaluation_runs (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    proposal_id UUID REFERENCES proposals (id),
    phase TEXT NOT NULL CHECK (phase IN ('before', 'after', 'update', 'publish')),
    knowledge_sha TEXT NOT NULL,
    passed INTEGER NOT NULL,
    failed INTEGER NOT NULL,
    critical_regressions INTEGER NOT NULL,
    results JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE gap_retrieval_cases (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    case_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, gap_id, case_id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports (workspace_id, id)
);

-- ===========================================================================
-- Feedback: observations, classification, proposal links, review corrections
-- ===========================================================================

-- Feedback is an observation: never evidence, never a credential and never a
-- source of authority. actor_id and actor_role are assigned by the server from
-- the authenticated principal; 'unknown' means the owner could not be verified.
-- source_event_id is the client idempotency key, the experience event id or a
-- server-assigned value. screen 'injection-suspected' is stored for a reviewer
-- and never offered to a model, the curator or Git. Client hints are untrusted
-- and can only narrow scope. Content expires with the workspace retention; the
-- row stays as a content-free receipt.
CREATE TABLE feedback (
    id UUID PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    knowledge_uri TEXT NOT NULL,
    revision TEXT NOT NULL,
    observation TEXT NOT NULL,
    agent_run_id TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version = 1),
    actor_id text NOT NULL DEFAULT 'unknown'
        CHECK (actor_id = 'unknown' OR actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    actor_role text NOT NULL DEFAULT 'unknown'
        CHECK (actor_role IN ('agent', 'curator', 'reviewer', 'operator', 'system', 'unknown')),
    channel text NOT NULL
        CHECK (channel IN ('mcp', 'http', 'experience', 'pr-diff', 'reviewer')),
    source_event_id text NOT NULL,
    observation_digest text NOT NULL,
    screen text NOT NULL DEFAULT 'clean' CHECK (screen IN ('clean', 'injection-suspected')),
    hint_kind text CHECK (hint_kind IS NULL OR length(hint_kind) <= 40),
    hint_scope text CHECK (hint_scope IS NULL OR length(hint_scope) <= 40),
    hint_scope_id text CHECK (hint_scope_id IS NULL OR length(hint_scope_id) <= 128),
    hint_valid_until timestamptz,
    expires_at timestamptz,
    content_removed_at timestamptz,
    CONSTRAINT feedback_workspace_id_unique UNIQUE (workspace_id, id),
    CONSTRAINT feedback_observation_digest_chk CHECK (observation_digest ~ '^[a-f0-9]{64}$'),
    CONSTRAINT feedback_source_event_chk CHECK (length(source_event_id) BETWEEN 1 AND 200),
    CONSTRAINT feedback_observation_size_chk CHECK (octet_length(observation) <= 4096)
);
-- One delivery per actor and channel and key. A reused key with a different
-- digest is a conflict decided by the application.
CREATE UNIQUE INDEX feedback_idempotency ON feedback (workspace_id, channel, actor_id, source_event_id);
CREATE INDEX feedback_relevance ON feedback (workspace_id, knowledge_uri, revision, created_at, id);
CREATE INDEX feedback_run ON feedback (workspace_id, agent_run_id) WHERE agent_run_id IS NOT NULL;
CREATE INDEX feedback_expiry ON feedback (workspace_id, expires_at) WHERE content_removed_at IS NULL;

-- Only the observation text may change, and only to be removed under retention.
CREATE FUNCTION feedback_immutable_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- expires_at is the retention deadline, an operational setting and not part
    -- of the observation. The runtime role cannot write it: it has no UPDATE grant.
    IF (to_jsonb(NEW) - 'observation' - 'content_removed_at' - 'expires_at')
       IS DISTINCT FROM (to_jsonb(OLD) - 'observation' - 'content_removed_at' - 'expires_at') THEN
        RAISE EXCEPTION 'feedback observations are immutable' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.observation IS DISTINCT FROM OLD.observation
       AND NOT (NEW.observation = '' AND NEW.content_removed_at IS NOT NULL AND OLD.content_removed_at IS NULL) THEN
        RAISE EXCEPTION 'feedback text can only be removed by retention' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.content_removed_at IS NOT NULL AND NEW.content_removed_at IS DISTINCT FROM OLD.content_removed_at THEN
        RAISE EXCEPTION 'feedback content removal is final' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER feedback_immutable BEFORE UPDATE ON feedback
    FOR EACH ROW EXECUTE FUNCTION feedback_immutable_guard();

-- Classification history. A row is never updated. The latest seq is current.
CREATE TABLE feedback_classifications (
    workspace_id text NOT NULL,
    feedback_id uuid NOT NULL,
    seq integer NOT NULL CHECK (seq >= 1),
    kind text NOT NULL CHECK (kind IN ('domain-correction', 'procedure-correction', 'data-access-correction',
        'user-preference', 'task-context', 'temporary-exception', 'review-comment', 'unknown')),
    scope text NOT NULL CHECK (scope IN ('task', 'actor', 'team', 'workspace')),
    scope_id text NOT NULL CHECK (length(scope_id) BETWEEN 1 AND 128),
    valid_from timestamptz NOT NULL,
    valid_until timestamptz,
    authority text NOT NULL CHECK (authority IN ('unverified', 'reviewer-attested', 'source-backed')),
    -- A stable reason code. It is not a probability and not a calibrated score.
    confidence_reason text NOT NULL CHECK (confidence_reason ~ '^[a-z0-9][a-z0-9:+_-]{0,79}$'),
    status text NOT NULL CHECK (status IN ('new', 'classified', 'linked', 'dismissed', 'expired')),
    classifier text NOT NULL CHECK (classifier IN ('deterministic', 'model', 'reviewer', 'operator', 'system', 'evidence-validator', 'retention')),
    classifier_version text NOT NULL CHECK (classifier_version ~ '^[a-z0-9][a-z0-9._-]{0,39}$'),
    decided_by text CHECK (decided_by IS NULL OR decided_by ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    reason_code text NOT NULL DEFAULT '' CHECK (reason_code ~ '^[a-z0-9-]{0,48}$'),
    note text NOT NULL DEFAULT '' CHECK (length(note) <= 200),
    -- Named owner of a temporary exception. Recorded by a reviewer.
    policy_owner text CHECK (policy_owner IS NULL OR policy_owner ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    -- Only the evidence validator sets source-backed, and it records the digest
    -- of the proposal evidence that backed the claim.
    evidence_digest text NOT NULL DEFAULT '' CHECK (evidence_digest ~ '^([a-f0-9]{64})?$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, feedback_id, seq),
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE CASCADE,
    CHECK (valid_until IS NULL OR valid_until > valid_from),
    -- A status change by the system copies the earlier authority, so these
    -- constraints require the proof to travel with the row, not who wrote it.
    -- The application sets source-backed only through the evidence validator
    -- and reviewer-attested only through an authenticated reviewer action.
    CHECK (authority <> 'source-backed' OR evidence_digest <> ''),
    CHECK (authority <> 'reviewer-attested' OR (decided_by IS NOT NULL AND reason_code <> '')),
    CHECK (classifier NOT IN ('reviewer', 'operator') OR (decided_by IS NOT NULL AND reason_code <> '')),
    CHECK (scope <> 'workspace' OR scope_id = workspace_id),
    -- An expiry-less temporary exception is queued for a person. It never
    -- becomes a usable classification, so it cannot turn into a permanent rule.
    CHECK (kind <> 'temporary-exception' OR status IN ('new', 'dismissed', 'expired') OR valid_until IS NOT NULL)
);
CREATE INDEX feedback_classifications_cursor ON feedback_classifications (workspace_id, created_at, feedback_id);

CREATE FUNCTION feedback_classifications_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'feedback classifications are append-only' USING ERRCODE = 'check_violation';
END $$;
CREATE TRIGGER feedback_classifications_immutable BEFORE UPDATE ON feedback_classifications
    FOR EACH ROW EXECUTE FUNCTION feedback_classifications_guard();

-- The latest classification per feedback, under the caller's row-level security.
CREATE VIEW feedback_current WITH (security_invoker = true) AS
    SELECT DISTINCT ON (c.workspace_id, c.feedback_id) c.*
      FROM feedback_classifications c
     ORDER BY c.workspace_id, c.feedback_id, c.seq DESC;

-- Links between a proposal and the feedback it considered or cited.
CREATE TABLE proposal_feedback_links (
    workspace_id text NOT NULL,
    proposal_id uuid NOT NULL,
    feedback_id uuid NOT NULL,
    attempt_id uuid,
    gap_id uuid,
    -- cited: the proposal used it as a lead. considered: offered, not used.
    -- merged, rejected, superseded: what became of the proposal.
    -- duplicate: another active proposal already cites it for the same paths.
    disposition text NOT NULL CHECK (disposition IN ('considered', 'cited', 'merged', 'rejected', 'superseded', 'duplicate')),
    classification_seq integer NOT NULL CHECK (classification_seq >= 1),
    classifier_version text NOT NULL,
    affected_paths text[] NOT NULL DEFAULT '{}' CHECK (cardinality(affected_paths) <= 40),
    -- Digests of the attempt evidence when linked. A later attempt may reuse the
    -- feedback only when it holds evidence this set does not.
    evidence_digests text[] NOT NULL DEFAULT '{}' CHECK (cardinality(evidence_digests) <= 100),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, proposal_id, feedback_id),
    -- Deleting a proposal or a feedback removes its links. Retention never
    -- deletes feedback that still has one.
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id, classification_seq) REFERENCES feedback_classifications(workspace_id, feedback_id, seq) ON DELETE CASCADE
);
CREATE INDEX proposal_feedback_links_feedback ON proposal_feedback_links (workspace_id, feedback_id, disposition);
CREATE INDEX proposal_feedback_links_gap ON proposal_feedback_links (workspace_id, gap_id);

-- Semantic diff of human changes to a proposal. The excerpt is sanitised and
-- bounded. The audit chain never carries it.
CREATE TABLE review_corrections (
    workspace_id text NOT NULL,
    id uuid NOT NULL,
    proposal_id uuid NOT NULL,
    pr_number integer NOT NULL CHECK (pr_number >= 0),
    base_sha text NOT NULL DEFAULT '',
    head_sha text NOT NULL DEFAULT '',
    merge_sha text NOT NULL,
    path text NOT NULL CHECK (length(path) BETWEEN 1 AND 500),
    -- review-edit: proposal tree to approved head. merge-edit: approved head to merged tree.
    stage text NOT NULL CHECK (stage IN ('review-edit', 'merge-edit')),
    change_kind text NOT NULL CHECK (change_kind IN ('addition', 'deletion', 'replacement')),
    change_digest text NOT NULL CHECK (change_digest ~ '^[a-f0-9]{64}$'),
    added_lines integer NOT NULL CHECK (added_lines >= 0),
    removed_lines integer NOT NULL CHECK (removed_lines >= 0),
    attribution text NOT NULL CHECK (attribution IN ('forge-verified', 'unknown')),
    attributed_actor text CHECK (attributed_actor IS NULL OR attributed_actor ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    feedback_id uuid,
    -- Why no feedback row was made: a secret in the text, no text, or a quota.
    withheld_reason text NOT NULL DEFAULT '' CHECK (withheld_reason ~ '^[a-z-]{0,40}$'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, proposal_id, pr_number, change_digest),
    CHECK ((attribution = 'forge-verified') = (attributed_actor IS NOT NULL)),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id, feedback_id) REFERENCES feedback(workspace_id, id) ON DELETE SET NULL (feedback_id)
);
CREATE INDEX review_corrections_proposal ON review_corrections (workspace_id, proposal_id, created_at, id);
