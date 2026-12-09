-- While a workspace is held, only the operator capability may move the active
-- release or re-enable retrieval. The runtime role may still place a hold,
-- bump the generation and disable retrieval. Promotion refuses a held
-- workspace in Go (ErrHeld); this trigger refuses it in the database too.
-- 001's workspaces_control_guard covers leaving the hold itself.
--
-- published_sha alone is not guarded: a published read serves only when
-- (active_release_id, published_sha) names a recorded release, so changing it
-- without active_release_id cannot select another release, only fail closed.
-- Local index fixtures (index.NewFixture, tests only) write it directly on a
-- new workspace, which starts held.
CREATE FUNCTION workspaces_held_pointer_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.publication_hold AND NOT akf_is_operator() AND (
        (OLD.active_release_id, OLD.active_publication_receipt_id, OLD.last_safe_release_id)
            IS DISTINCT FROM (NEW.active_release_id, NEW.active_publication_receipt_id, NEW.last_safe_release_id)
        OR (OLD.retrieval_unavailable AND NOT NEW.retrieval_unavailable)
    ) THEN
        RAISE EXCEPTION 'moving the active release of a held workspace requires the operator role' USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workspaces_held_pointer_guard
    BEFORE UPDATE OF active_release_id, active_publication_receipt_id, last_safe_release_id, retrieval_unavailable ON workspaces
    FOR EACH ROW EXECUTE FUNCTION workspaces_held_pointer_guard();
