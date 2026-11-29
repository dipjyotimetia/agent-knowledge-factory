-- KF-25: persistent publication control, release quarantine and rollback.
--
-- publication_hold remains the single stored flag. publication_mode is derived
-- from it so legacy readers and the new vocabulary can never disagree.

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator') THEN
        CREATE ROLE akf_operator NOLOGIN NOSUPERUSER NOBYPASSRLS;
    END IF;
EXCEPTION
    WHEN insufficient_privilege THEN
        RAISE NOTICE 'akf_operator was not created. Only a superuser can resume publication until it exists.';
END $$;

-- The operator capability is a database role, not a request field. The runtime
-- application role is never a member of akf_operator.
CREATE FUNCTION akf_is_operator() RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false)
        OR CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator')
                THEN pg_has_role(current_user, 'akf_operator', 'MEMBER') ELSE false END
$$;

ALTER TABLE workspaces
    ADD COLUMN publication_mode text GENERATED ALWAYS AS (CASE WHEN publication_hold THEN 'held' ELSE 'normal' END) STORED,
    ADD COLUMN hold_reason_code text NOT NULL DEFAULT '',
    ADD COLUMN hold_actor text NOT NULL DEFAULT '',
    ADD COLUMN held_at timestamptz,
    ADD COLUMN last_safe_release_id uuid,
    ADD COLUMN retrieval_unavailable boolean NOT NULL DEFAULT false;
ALTER TABLE workspaces ADD FOREIGN KEY (id, last_safe_release_id) REFERENCES knowledge_releases(workspace_id, id);

ALTER TABLE publication_operations DROP CONSTRAINT publication_operations_trigger_check;
ALTER TABLE publication_operations ADD CONSTRAINT publication_operations_trigger_check
    CHECK (trigger IN ('push', 'pr-merge', 'pr-head', 'reconcile', 'bootstrap', 'operator', 'resume'));

CREATE TABLE release_quarantines (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    git_sha text NOT NULL CHECK (git_sha ~ '^[a-f0-9]{40}$'),
    release_id uuid,
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    -- path -> sha256 of content that differed from the last safe release.
    -- NULL means the changed content could not be identified, so every
    -- descendant of git_sha stays denied until the quarantine is cleared.
    invalid_digests jsonb CHECK (invalid_digests IS NULL OR jsonb_typeof(invalid_digests) = 'object'),
    opened_at timestamptz NOT NULL DEFAULT now(),
    opened_by text NOT NULL,
    opened_generation bigint NOT NULL,
    cleared_at timestamptz,
    cleared_by text,
    clear_reason_code text CHECK (clear_reason_code IS NULL OR clear_reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    receipt_id uuid,
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id),
    CHECK ((cleared_at IS NULL) = (cleared_by IS NULL) AND (cleared_at IS NULL) = (clear_reason_code IS NULL))
);
CREATE UNIQUE INDEX release_quarantine_open ON release_quarantines(workspace_id, git_sha) WHERE cleared_at IS NULL;
CREATE INDEX release_quarantine_sha ON release_quarantines(workspace_id, git_sha);

CREATE TABLE publication_control_events (
    workspace_id text NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    kind text NOT NULL CHECK (kind IN ('hold', 'rollback', 'resume', 'quarantine', 'clear-quarantine')),
    outcome text NOT NULL CHECK (outcome IN ('applied', 'rejected')),
    actor text NOT NULL CHECK (actor <> ''),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9-]{2,47}$'),
    -- Stable, alert-safe code for a rejected command, such as critical-retrieval.
    outcome_code text NOT NULL DEFAULT '' CHECK (outcome_code ~ '^[a-z0-9-]{0,48}$'),
    note text NOT NULL DEFAULT '' CHECK (length(note) <= 200),
    expected_generation bigint,
    generation_before bigint NOT NULL,
    generation_after bigint NOT NULL,
    request_digest text NOT NULL CHECK (request_digest ~ '^[a-f0-9]{64}$'),
    git_sha text NOT NULL DEFAULT '',
    previous_release_id uuid,
    target_release_id uuid,
    previous_receipt_id uuid,
    target_receipt_id uuid,
    operation_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, previous_release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, target_release_id) REFERENCES knowledge_releases(workspace_id, id),
    FOREIGN KEY (workspace_id, previous_receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, target_receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id)
);
-- A retried command with the same canonical payload resolves to one applied event.
CREATE UNIQUE INDEX publication_control_idempotent ON publication_control_events(workspace_id, request_digest)
    WHERE outcome = 'applied';
CREATE INDEX publication_control_order ON publication_control_events(workspace_id, seq);

-- Release proof is tracked per release and separately from the gap lifecycle.
-- A verified gap stays verified. This table says whether its proof describes
-- a release that is currently being served.
CREATE TABLE gap_release_effects (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    release_id uuid NOT NULL,
    proof_kind text NOT NULL CHECK (proof_kind IN ('retrieval')),
    effect text NOT NULL CHECK (effect IN ('effective', 'inactive', 'invalidated')),
    reason_code text NOT NULL DEFAULT '',
    control_event_id uuid,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, gap_id, release_id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id)
);

ALTER TABLE gap_reports ADD COLUMN recurrence_of uuid;
ALTER TABLE gap_reports ADD FOREIGN KEY (workspace_id, recurrence_of) REFERENCES gap_reports(workspace_id, id);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['release_quarantines', 'publication_control_events', 'gap_release_effects']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;

-- Only the operator capability may leave a hold or write control state. The
-- runtime role may place a workspace in a hold, never lift one.
CREATE FUNCTION workspaces_control_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.publication_hold AND NOT NEW.publication_hold AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'leaving a publication hold requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workspaces_control_guard BEFORE UPDATE OF publication_hold ON workspaces
    FOR EACH ROW EXECUTE FUNCTION workspaces_control_guard();

CREATE FUNCTION publication_control_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        -- Deleting a whole workspace is the only way events leave the table.
        RETURN OLD;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'publication control events are immutable' USING ERRCODE = '42501';
    END IF;
    IF NEW.kind <> 'hold' AND NOT akf_is_operator() THEN
        RAISE EXCEPTION 'only the operator role may record % events', NEW.kind USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER publication_control_events_guard BEFORE INSERT OR UPDATE OR DELETE ON publication_control_events
    FOR EACH ROW EXECUTE FUNCTION publication_control_events_guard();

CREATE FUNCTION release_quarantines_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'release quarantines are retained' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'UPDATE' AND (OLD.workspace_id, OLD.id, OLD.git_sha, OLD.reason_code, OLD.opened_at, OLD.opened_by, OLD.opened_generation)
        IS DISTINCT FROM (NEW.workspace_id, NEW.id, NEW.git_sha, NEW.reason_code, NEW.opened_at, NEW.opened_by, NEW.opened_generation) THEN
        RAISE EXCEPTION 'the opening record of a quarantine is immutable' USING ERRCODE = '42501';
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.cleared_at IS NOT NULL THEN
        RAISE EXCEPTION 'a cleared quarantine is immutable' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER release_quarantines_guard BEFORE UPDATE OR DELETE ON release_quarantines
    FOR EACH ROW EXECUTE FUNCTION release_quarantines_guard();

-- Bootstrap: every existing workspace starts held. A previously served pointer
-- without a release receipt is legacy and is not served until a verified
-- release is installed through the resume procedure. Lift FORCE for the owner
-- inside this migration transaction so every workspace is covered.
ALTER TABLE workspaces NO FORCE ROW LEVEL SECURITY;
ALTER TABLE publication_control_events NO FORCE ROW LEVEL SECURITY;
UPDATE workspaces SET
    hold_reason_code = CASE WHEN publication_hold THEN hold_reason_code ELSE 'upgrade-bootstrap' END,
    hold_actor = CASE WHEN publication_hold THEN hold_actor ELSE 'migration' END,
    held_at = CASE WHEN publication_hold THEN held_at ELSE now() END,
    publication_generation = publication_generation + CASE WHEN publication_hold THEN 0 ELSE 1 END,
    publication_hold = true,
    retrieval_unavailable = (published_sha <> '' AND active_release_id IS NULL);

INSERT INTO publication_control_events(workspace_id, id, kind, outcome, actor, reason_code, expected_generation,
        generation_before, generation_after, request_digest, git_sha)
    SELECT id, gen_random_uuid(), 'hold', 'applied', 'migration', 'upgrade-bootstrap', NULL,
        publication_generation, publication_generation,
        encode(sha256(convert_to('migration-011:' || id, 'UTF8')), 'hex'), published_sha
    FROM workspaces;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
ALTER TABLE publication_control_events FORCE ROW LEVEL SECURITY;
