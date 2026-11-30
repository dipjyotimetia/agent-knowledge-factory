-- KF-33 knowledge lifecycle, claim authority and conflict resolution.
--
-- Additive. Nothing here rewrites an earlier migration or grandfathers old
-- data. Items indexed before this migration have no lifecycle metadata: they
-- keep being served, are reported as incomplete, hold no claim authority and
-- have no review record. The one data change is last_reviewed_at. Until now an
-- item with no human verification was stamped with the time it was indexed,
-- which is not a review. Those values cannot be told apart from real ones, so
-- they are cleared and the next index of a release derives them again from the
-- human verification events in Git.

-- The digest an item's text is withdrawn and remediated by. It covers the text
-- an agent can read, so a remediation that changes the guidance is visible and
-- a rewritten metadata block alone is not.
CREATE FUNCTION knowledge_content_digest(title text, description text, body text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
    SELECT encode(sha256(convert_to(coalesce(title, '') || E'\n' || coalesce(description, '') || E'\n' || coalesce(body, ''), 'UTF8')), 'hex')
$$;

UPDATE knowledge_items SET last_reviewed_at = NULL WHERE last_reviewed_at IS NOT NULL;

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

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['knowledge_claims', 'claim_conflicts', 'knowledge_lifecycle_events', 'knowledge_withdrawals', 'review_tasks']
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;

-- The learning candidate kind for an unresolved claim conflict. A conflict is
-- deterministic, so it rides the shared candidate, quota and gap outbox like a
-- source drift does.
ALTER TABLE learning_candidates DROP CONSTRAINT learning_candidates_kind_check;
ALTER TABLE learning_candidates ADD CONSTRAINT learning_candidates_kind_check
    CHECK (kind IN ('retrieval-miss', 'recurring-knowledge-failure', 'human-correction',
        'repeated-tool-misuse', 'drift', 'procedure-opportunity', 'knowledge-conflict'));

-- Whether an item may be served, from its stored lifecycle block. It is a pure
-- function of the stored metadata and the clock the caller passes, so every read
-- path asks the same question. No block is a legacy item and is served. A block
-- it cannot read, a scope narrower than the workspace, an interval that has not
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
-- changed text can be read so the remediation can be evaluated.
CREATE FUNCTION knowledge_withdrawn(ws text, uri text, title text, description text, body text, strict boolean) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM knowledge_withdrawals w
        WHERE w.workspace_id = ws AND w.knowledge_uri = uri AND w.active
          AND (strict OR w.content_digest = '' OR w.content_digest = knowledge_content_digest(title, description, body)))
$$;
