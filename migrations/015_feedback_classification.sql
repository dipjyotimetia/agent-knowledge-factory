-- KF-29 human feedback classification and learning. Feedback is an
-- observation: never evidence, never a credential and never a source of
-- authority. This migration is additive. It supersedes the KF-17 workspace-wide
-- consumed marker for new processing: nothing here reads or writes consumed_at.
--
--   feedback                  immutable observation (extended, not rewritten)
--   feedback_classifications  append-only classification history
--   feedback_current          latest classification per feedback (security invoker)
--   proposal_feedback_links   one row per proposal and feedback, with a disposition
--   review_corrections        semantic diff of what a human changed in a pull request
--
-- Every new table is workspace scoped under FORCE ROW LEVEL SECURITY.

-- ---------------------------------------------------------------------------
-- Immutable observation fields.
-- ---------------------------------------------------------------------------
ALTER TABLE feedback
    ADD COLUMN schema_version integer NOT NULL DEFAULT 1 CHECK (schema_version = 1),
    -- Assigned by the server from the authenticated principal. A request field
    -- never sets them. 'unknown' means the owner could not be verified.
    ADD COLUMN actor_id text NOT NULL DEFAULT 'unknown'
        CHECK (actor_id = 'unknown' OR actor_id ~ '^[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$'),
    ADD COLUMN actor_role text NOT NULL DEFAULT 'unknown'
        CHECK (actor_role IN ('agent', 'curator', 'reviewer', 'operator', 'system', 'unknown')),
    ADD COLUMN channel text NOT NULL DEFAULT 'legacy'
        CHECK (channel IN ('mcp', 'http', 'experience', 'pr-diff', 'reviewer', 'legacy')),
    -- Client idempotency key, the experience event ID, or a server-assigned
    -- value. Legacy clients that send none get a server value and no dedup.
    ADD COLUMN source_event_id text,
    ADD COLUMN observation_digest text,
    -- clean, or injection-suspected: stored for a reviewer, never offered to a
    -- model, the curator or Git.
    ADD COLUMN screen text NOT NULL DEFAULT 'clean' CHECK (screen IN ('clean', 'injection-suspected')),
    -- Client hints. They are untrusted and can only narrow scope.
    ADD COLUMN hint_kind text CHECK (hint_kind IS NULL OR length(hint_kind) <= 40),
    ADD COLUMN hint_scope text CHECK (hint_scope IS NULL OR length(hint_scope) <= 40),
    ADD COLUMN hint_scope_id text CHECK (hint_scope_id IS NULL OR length(hint_scope_id) <= 128),
    ADD COLUMN hint_valid_until timestamptz,
    -- Content expires with the workspace retention. The row stays as a
    -- content-free receipt: ids, digest and timestamps.
    ADD COLUMN expires_at timestamptz,
    ADD COLUMN content_removed_at timestamptz,
    ADD COLUMN legacy boolean NOT NULL DEFAULT false;

-- Existing rows predate classification. They are kept, marked legacy and
-- classified unverified/unknown below. consumed_at stays as legacy metadata and
-- is not proof that a proposal used the observation.
UPDATE feedback SET legacy = true, source_event_id = 'legacy:' || id::text,
    observation_digest = encode(sha256(convert_to(observation, 'UTF8')), 'hex');

-- Derive the owner only where it can be verified: a recorded run summary, or
-- exactly one actor who filed a gap for that run.
UPDATE feedback f SET actor_id = r.actor_id
    FROM experience_run_summaries r
    WHERE r.workspace_id = f.workspace_id AND r.run_id = f.agent_run_id AND f.agent_run_id IS NOT NULL;
UPDATE feedback f SET actor_id = o.actor
    FROM (SELECT g.workspace_id, g.agent_run_id AS run, min(substr(g.agent_id, 7)) AS actor
            FROM gap_reports g
           WHERE g.agent_id ~ '^actor:[A-Za-z0-9][A-Za-z0-9_.@-]{0,127}$' AND g.agent_run_id IS NOT NULL
           GROUP BY g.workspace_id, g.agent_run_id
          HAVING count(DISTINCT g.agent_id) = 1) o
    WHERE f.actor_id = 'unknown' AND o.workspace_id = f.workspace_id AND o.run = f.agent_run_id;
UPDATE feedback f SET expires_at = f.created_at + make_interval(days => w.retention_days)
    FROM workspaces w WHERE w.id = f.workspace_id;

ALTER TABLE feedback ALTER COLUMN source_event_id SET NOT NULL;
ALTER TABLE feedback ALTER COLUMN observation_digest SET NOT NULL;
ALTER TABLE feedback ADD CONSTRAINT feedback_observation_digest_chk CHECK (observation_digest ~ '^[a-f0-9]{64}$');
ALTER TABLE feedback ADD CONSTRAINT feedback_source_event_chk CHECK (length(source_event_id) BETWEEN 1 AND 200);
ALTER TABLE feedback ADD CONSTRAINT feedback_observation_size_chk CHECK (octet_length(observation) <= 4096) NOT VALID;
-- One delivery per actor and channel and key. A reused key with a different
-- digest is a conflict decided by the application.
CREATE UNIQUE INDEX feedback_idempotency ON feedback (workspace_id, channel, actor_id, source_event_id);
CREATE INDEX feedback_relevance ON feedback (workspace_id, knowledge_uri, revision, created_at, id);
CREATE INDEX feedback_run ON feedback (workspace_id, agent_run_id) WHERE agent_run_id IS NOT NULL;
CREATE INDEX feedback_expiry ON feedback (workspace_id, expires_at) WHERE content_removed_at IS NULL;

-- Only the observation text may change, and only to be removed under retention.
-- consumed_at is legacy and may still be written by an old binary.
CREATE FUNCTION feedback_immutable_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- expires_at is the retention deadline, an operational setting and not part
    -- of the observation. The runtime role cannot write it: it has no UPDATE grant.
    IF (to_jsonb(NEW) - 'observation' - 'content_removed_at' - 'consumed_at' - 'expires_at')
       IS DISTINCT FROM (to_jsonb(OLD) - 'observation' - 'content_removed_at' - 'consumed_at' - 'expires_at') THEN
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

-- ---------------------------------------------------------------------------
-- Classification history. A row is never updated. The latest seq is current.
-- ---------------------------------------------------------------------------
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

CREATE VIEW feedback_current WITH (security_invoker = true) AS
    SELECT DISTINCT ON (c.workspace_id, c.feedback_id) c.*
      FROM feedback_classifications c
     ORDER BY c.workspace_id, c.feedback_id, c.seq DESC;

-- Every migrated row is unverified and unknown. A person can classify it.
INSERT INTO feedback_classifications (workspace_id, feedback_id, seq, kind, scope, scope_id, valid_from, authority,
        confidence_reason, status, classifier, classifier_version)
    SELECT f.workspace_id, f.id, 1, 'unknown', 'task', coalesce(f.agent_run_id, f.id::text), f.created_at, 'unverified',
        'legacy-migrated', 'new', 'system', 'migration-15'
      FROM feedback f;

-- ---------------------------------------------------------------------------
-- Links between a proposal and the feedback it considered or cited.
-- ---------------------------------------------------------------------------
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

-- ---------------------------------------------------------------------------
-- Semantic diff of human changes to a proposal. The excerpt is sanitised and
-- bounded. The audit chain never carries it.
-- ---------------------------------------------------------------------------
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

-- The KF-23 per-attempt feedback selection no longer reserves a feedback for one
-- attempt across the workspace. Two attempts may select the same observation.
-- Links, not a unique key, decide whether a proposal may use it.
DO $$
DECLARE c text;
BEGIN
    FOR c IN SELECT con.conname FROM pg_constraint con
        WHERE con.conrelid = 'attempt_feedback'::regclass AND con.contype = 'u'
          AND (SELECT array_agg(a.attname::text ORDER BY a.attname) FROM pg_attribute a
               WHERE a.attrelid = con.conrelid AND a.attnum = ANY (con.conkey)) = ARRAY['feedback_id', 'workspace_id']
    LOOP
        EXECUTE format('ALTER TABLE attempt_feedback DROP CONSTRAINT %I', c);
    END LOOP;
END $$;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['feedback_classifications', 'proposal_feedback_links', 'review_corrections']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
