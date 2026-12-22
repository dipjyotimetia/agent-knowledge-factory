-- Publication: operations, candidates, receipts, releases, control, and the
-- source provenance of releases.

-- ===========================================================================
-- Publication: operations, candidates, receipts, releases and control
-- ===========================================================================

-- Webhook replay is keyed on the signed payload, not only the unsigned
-- delivery id.
CREATE TABLE webhook_deliveries (
    workspace_id TEXT NOT NULL REFERENCES workspaces (id),
    delivery_id TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    event text,
    payload_digest text,
    PRIMARY KEY (workspace_id, delivery_id)
);
CREATE UNIQUE INDEX webhook_deliveries_payload_once
    ON webhook_deliveries (workspace_id, event, payload_digest) WHERE payload_digest IS NOT NULL;

-- attempts counts claims. Transient failures back off and stop after the
-- configured maximum.
CREATE TABLE publication_operations (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    trigger text NOT NULL CHECK (trigger IN ('push', 'pr-merge', 'pr-head', 'reconcile', 'bootstrap', 'operator', 'resume')),
    repository text NOT NULL,
    branch text NOT NULL,
    installation text NOT NULL DEFAULT '',
    observed_sha text NOT NULL DEFAULT '',
    proposal_id uuid,
    delivery_id text,
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','validating','staged','rejected','promoted','superseded','held')),
    lease_token bigint NOT NULL DEFAULT 0,
    lease_until timestamptz,
    available_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, delivery_id),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id),
    FOREIGN KEY (workspace_id, delivery_id) REFERENCES webhook_deliveries(workspace_id, delivery_id)
);
CREATE INDEX publication_pending ON publication_operations(workspace_id, available_at)
    WHERE state IN ('queued', 'validating', 'staged');
CREATE UNIQUE INDEX publication_periodic_pending ON publication_operations(workspace_id)
    WHERE trigger = 'reconcile' AND state IN ('queued', 'validating', 'staged');
CREATE INDEX publication_operations_finished ON publication_operations (workspace_id, created_at)
    WHERE state IN ('rejected', 'promoted', 'superseded', 'held');

CREATE TABLE publication_candidates (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    operation_id uuid,
    tree_digest text NOT NULL,
    expires_at timestamptz NOT NULL DEFAULT now() + interval '1 day',
    PRIMARY KEY (workspace_id,id),
    FOREIGN KEY (workspace_id,operation_id) REFERENCES publication_operations(workspace_id,id)
);

CREATE TABLE publication_receipts (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    candidate_id uuid NOT NULL,
    operation_id uuid,
    proposal_id uuid,
    lease_token bigint NOT NULL,
    baseline_sha text NOT NULL,
    generation bigint NOT NULL,
    git_sha text NOT NULL,
    tree_digest text NOT NULL,
    policy_digest text NOT NULL,
    dataset_digest text NOT NULL,
    evaluator_digest text NOT NULL,
    outcome text NOT NULL CHECK (outcome IN ('passed','rejected')),
    reason text NOT NULL,
    results jsonb NOT NULL,
    -- The tree served from git_sha, and the merged files it leaves out because
    -- their change has no valid evidence: path, digest of the text left out,
    -- the commit whose approved text is served instead, and the reason.
    served_digest text NOT NULL DEFAULT '',
    withheld jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(withheld) = 'array'),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, candidate_id),
    FOREIGN KEY (workspace_id, operation_id) REFERENCES publication_operations(workspace_id, id),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id)
);
CREATE INDEX publication_receipts_by_time ON publication_receipts (workspace_id, created_at, candidate_id);

-- pruned_at marks a release whose staged index rows were deleted by retention.
-- A pruned release is refused as a rollback or replay target. The release row,
-- its receipt and its control history are kept.
CREATE TABLE knowledge_releases (
    workspace_id text NOT NULL REFERENCES workspaces(id),
    id uuid NOT NULL,
    repository text NOT NULL,
    git_sha text NOT NULL,
    tree_digest text NOT NULL,
    policy_digest text NOT NULL,
    dataset_digest text NOT NULL,
    receipt_id uuid NOT NULL,
    served_digest text NOT NULL DEFAULT '',
    installed_at timestamptz NOT NULL DEFAULT now(),
    pruned_at timestamptz,
    PRIMARY KEY (workspace_id, id),
    UNIQUE (workspace_id, repository, git_sha, tree_digest, served_digest, policy_digest, dataset_digest),
    FOREIGN KEY (workspace_id, receipt_id) REFERENCES publication_receipts(workspace_id, candidate_id)
);

ALTER TABLE workspaces ADD FOREIGN KEY (id, active_release_id) REFERENCES knowledge_releases(workspace_id, id);
ALTER TABLE workspaces ADD FOREIGN KEY (id, active_publication_receipt_id)
    REFERENCES publication_receipts(workspace_id, candidate_id);
ALTER TABLE workspaces ADD FOREIGN KEY (id, last_safe_release_id) REFERENCES knowledge_releases(workspace_id, id);

CREATE TABLE proposal_merge_links (
    workspace_id text NOT NULL,
    proposal_id uuid NOT NULL,
    pr_number integer NOT NULL,
    merge_sha text NOT NULL,
    release_id uuid NOT NULL,
    head_sha text NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, proposal_id, pr_number, merge_sha),
    FOREIGN KEY (workspace_id, proposal_id) REFERENCES proposals(workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id)
);
CREATE INDEX proposal_merge_links_by_time ON proposal_merge_links (workspace_id, recorded_at, proposal_id);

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
CREATE INDEX release_quarantines_by_time ON release_quarantines (workspace_id, opened_at);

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

-- Only the operator capability may write control state other than a hold.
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

-- Release proof is tracked per release and separately from the gap lifecycle.
-- A verified gap stays verified. This table says whether its proof describes
-- a release that is currently being served. The foreign key to the execution
-- comparison is added in the execution replay section.
CREATE TABLE gap_release_effects (
    workspace_id text NOT NULL,
    gap_id uuid NOT NULL,
    release_id uuid NOT NULL,
    proof_kind text NOT NULL CHECK (proof_kind IN ('retrieval', 'execution')),
    effect text NOT NULL CHECK (effect IN ('effective', 'inactive', 'invalidated')),
    reason_code text NOT NULL DEFAULT '',
    control_event_id uuid,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    -- The comparison that proved the effect, when the proof is execution.
    comparison_id uuid,
    PRIMARY KEY (workspace_id, gap_id, release_id),
    FOREIGN KEY (workspace_id, gap_id) REFERENCES gap_reports(workspace_id, id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases(workspace_id, id),
    CONSTRAINT gap_release_effects_execution_needs_comparison
        CHECK (proof_kind <> 'execution' OR comparison_id IS NOT NULL)
);

-- Release notification outbox. A row is written in the same transaction as a
-- release promotion when notifications are configured. It names the release
-- and the publication generation only: no knowledge content, no subscriber
-- URL and no secret. Deliveries hold per-subscriber state for the worker's
-- signed webhook loop. The subscriber is the configured name, never the URL.
CREATE TABLE release_notifications (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    id uuid NOT NULL,
    release_id uuid NOT NULL,
    git_sha text NOT NULL CHECK (git_sha <> ''),
    generation bigint NOT NULL,
    withheld integer NOT NULL DEFAULT 0 CHECK (withheld >= 0),
    published_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id)
);
CREATE INDEX release_notifications_recent ON release_notifications (workspace_id, published_at);

CREATE TABLE release_notification_deliveries (
    workspace_id text NOT NULL,
    notification_id uuid NOT NULL,
    subscriber text NOT NULL CHECK (subscriber ~ '^[a-z0-9][a-z0-9_-]{0,63}$'),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'delivered', 'failed')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_status integer NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT '' CHECK (length(last_error) <= 64),
    delivered_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, notification_id, subscriber),
    FOREIGN KEY (workspace_id, notification_id) REFERENCES release_notifications (workspace_id, id) ON DELETE CASCADE
);
CREATE INDEX release_notification_deliveries_due ON release_notification_deliveries (workspace_id, next_attempt_at)
    WHERE state = 'pending';

-- ===========================================================================
-- Source provenance of releases and trust withdrawals
-- ===========================================================================

-- Reverse links from an item of one release to the exact source and snapshot
-- behind it. Keyed by release and URI, so a rollback to an old release finds
-- the links that were true when that release was installed. A revoked link
-- is permanent for that release.
CREATE TABLE knowledge_source_links (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    knowledge_uri text NOT NULL CHECK (length(knowledge_uri) BETWEEN 1 AND 1000),
    source_id text NOT NULL,
    location text NOT NULL CHECK (length(location) BETWEEN 1 AND 1000),
    version text NOT NULL DEFAULT '',
    digest text NOT NULL DEFAULT '',
    snapshot_id uuid,
    link_state text NOT NULL DEFAULT 'active' CHECK (link_state IN ('active', 'revoked')),
    revoked_at timestamptz,
    revocation_id uuid,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id, knowledge_uri, source_id, location, version),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id),
    FOREIGN KEY (workspace_id, snapshot_id) REFERENCES source_snapshots (workspace_id, id) ON DELETE SET NULL (snapshot_id),
    CHECK ((link_state = 'revoked') = (revoked_at IS NOT NULL))
);
CREATE INDEX knowledge_source_links_source ON knowledge_source_links (workspace_id, source_id, location);
CREATE INDEX knowledge_source_links_snapshot ON knowledge_source_links (workspace_id, snapshot_id) WHERE snapshot_id IS NOT NULL;
CREATE INDEX knowledge_source_links_release ON knowledge_source_links (workspace_id, release_id);

-- A release has a manifest only when every item's cited source was resolved to
-- a registered source. A release without one has incomplete links, so a
-- revocation cannot say which items it affects and holds the workspace.
CREATE TABLE release_source_manifests (
    workspace_id text NOT NULL REFERENCES workspaces (id),
    release_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('complete')),
    items integer NOT NULL CHECK (items >= 0),
    links integer NOT NULL CHECK (links >= 0),
    built_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, release_id),
    FOREIGN KEY (workspace_id, release_id) REFERENCES knowledge_releases (workspace_id, id)
);

-- Append-only audit of trust withdrawals. No source text, URL or token.
CREATE TABLE revocation_events (
    workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    id uuid NOT NULL,
    seq bigint GENERATED ALWAYS AS IDENTITY,
    source_id text NOT NULL,
    location text NOT NULL DEFAULT '',
    kind text NOT NULL CHECK (kind IN ('source-denied', 'permission-change', 'deleted', 'shareability-withdrawn', 'source-removed', 'operator')),
    reason_code text NOT NULL CHECK (reason_code ~ '^[a-z0-9-]{2,48}$'),
    actor text NOT NULL CHECK (actor <> ''),
    release_id uuid,
    affected_items integer NOT NULL DEFAULT 0 CHECK (affected_items >= 0),
    links_complete boolean NOT NULL,
    held boolean NOT NULL DEFAULT false,
    retrieval_disabled boolean NOT NULL DEFAULT false,
    purged_snapshots integer NOT NULL DEFAULT 0 CHECK (purged_snapshots >= 0),
    generation_before bigint NOT NULL,
    generation_after bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, id),
    FOREIGN KEY (workspace_id, source_id) REFERENCES source_connections (workspace_id, source_id)
);
CREATE INDEX revocation_events_order ON revocation_events (workspace_id, seq);
CREATE INDEX revocation_events_by_time ON revocation_events (workspace_id, created_at);

CREATE FUNCTION revocation_events_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'revocation events are append-only' USING ERRCODE = '42501';
END $$;
CREATE TRIGGER revocation_events_guard BEFORE UPDATE OR DELETE ON revocation_events
    FOR EACH ROW EXECUTE FUNCTION revocation_events_guard();
