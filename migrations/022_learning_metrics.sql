-- KF-36 learning effectiveness metrics.
--
-- Additive and index-only. A learning metrics report is computed on demand from
-- tables that already exist (run summaries, gap and proposal events, publication
-- and execution receipts), so this migration adds no table, no column and no
-- denormalised counter, and nothing here rewrites an earlier migration. Number
-- 021 is reserved for KF-37 and is intentionally absent.
--
-- Every index leads with workspace_id, the same key the row-level security
-- policies filter on, then the time column the report windows by. They make a
-- bounded range (at most 90 days) an index range scan instead of a scan of the
-- whole table, which is what keeps the report inside its query budget. No index
-- is partial on mutable state that a report must not depend on.

-- Windowed by the event time of the run completion.
CREATE INDEX IF NOT EXISTS experience_runs_completed
    ON experience_run_summaries (workspace_id, completed_at, run_id)
    WHERE status = 'completed';

-- Gap lifecycle receipts: first published, first verified, first rejected.
CREATE INDEX IF NOT EXISTS gap_events_by_state
    ON gap_events (workspace_id, to_state, created_at, gap_id);

-- Canonical gaps by creation time, and linked recurrences by the gap they recur.
CREATE INDEX IF NOT EXISTS gap_reports_created
    ON gap_reports (workspace_id, created_at, id);
CREATE INDEX IF NOT EXISTS gap_reports_recurrence
    ON gap_reports (workspace_id, recurrence_of, created_at)
    WHERE recurrence_of IS NOT NULL;

-- Terminal proposal decisions.
CREATE INDEX IF NOT EXISTS proposal_merge_links_by_time
    ON proposal_merge_links (workspace_id, recorded_at, proposal_id);

-- Retrieval observed by the server.
CREATE INDEX IF NOT EXISTS query_logs_by_time
    ON query_logs (workspace_id, created_at);

-- Candidate evaluation receipts and finished replay comparisons.
CREATE INDEX IF NOT EXISTS publication_receipts_by_time
    ON publication_receipts (workspace_id, created_at, candidate_id);
CREATE INDEX IF NOT EXISTS execution_receipts_by_time
    ON execution_receipts (workspace_id, created_at, comparison_id);

-- Incident records read by the unsafe exposure measure.
CREATE INDEX IF NOT EXISTS release_quarantines_by_time
    ON release_quarantines (workspace_id, opened_at);
CREATE INDEX IF NOT EXISTS revocation_events_by_time
    ON revocation_events (workspace_id, created_at);

-- Signals of recurring candidates are joined by run. The feedback join uses
-- feedback_run from migration 015.
CREATE INDEX IF NOT EXISTS candidate_signals_by_run
    ON candidate_signals (workspace_id, run_id) WHERE counted;
