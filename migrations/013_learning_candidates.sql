-- KF-27 proactive gap discovery. A learning candidate is a ranked hypothesis
-- derived from experience events. It is never evidence, never approved
-- knowledge and cannot publish. Rows hold typed identifiers, enumerated
-- reasons and counts only: no run text, correction text, tool argument or
-- prompt column exists. One detector checkpoint and one candidate-to-gap
-- outbox serve every detector kind (KF-27, 30, 31, 33, 36).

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
        'repeated-tool-misuse', 'drift', 'procedure-opportunity')),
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

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['detector_checkpoints', 'learning_candidates', 'candidate_signals', 'candidate_gap_links']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;

-- Dismissal is an operator decision. The runtime role may move a candidate
-- through observed, eligible, linked and expired, and may never dismiss one or
-- reopen a dismissed one. akf_is_operator() comes from migration 011.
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
