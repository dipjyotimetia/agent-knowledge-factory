-- Row-level security for every tenant table created by 001 to 007.

-- ===========================================================================
-- Row-level security
-- ===========================================================================
-- Every tenant table is ENABLEd and FORCEd under a policy on akf.workspace_id.
-- The app and operator roles are not superusers and do not bypass RLS.

ALTER TABLE workspaces ENABLE ROW LEVEL SECURITY;
ALTER TABLE workspaces FORCE ROW LEVEL SECURITY;
CREATE POLICY workspaces_isolation ON workspaces
    USING (id = current_setting('akf.workspace_id', true))
    WITH CHECK (id = current_setting('akf.workspace_id', true));

-- The original operational tables carry a policy named <table>_workspace.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'source_connections', 'source_snapshots', 'knowledge_items', 'knowledge_search_index',
        'agent_runs', 'gap_reports', 'gap_events', 'evidence_links', 'proposals', 'validation_runs',
        'evaluation_cases', 'evaluation_runs', 'audit_events', 'feedback', 'webhook_deliveries',
        'query_logs'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY %I ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))',
            t || '_workspace',
            t
        );
    END LOOP;
END $$;

-- Every other tenant table carries a policy named workspace_isolation.
DO $$
DECLARE
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        -- sources
        'source_checkpoints', 'source_objects', 'source_changes', 'source_sync_runs', 'source_access_state',
        'source_webhook_receipts', 'source_sync_requests',
        -- knowledge index
        'knowledge_sections', 'knowledge_embeddings', 'knowledge_ann_embeddings',
        -- gaps
        'gap_retrieval_cases',
        -- feedback
        'feedback_classifications', 'proposal_feedback_links', 'review_corrections',
        -- publication
        'publication_operations', 'publication_candidates', 'publication_receipts', 'knowledge_releases',
        'proposal_merge_links', 'release_quarantines', 'publication_control_events', 'gap_release_effects',
        'release_notifications', 'release_notification_deliveries',
        -- source provenance
        'knowledge_source_links', 'release_source_manifests', 'revocation_events',
        -- investigations
        'investigation_attempts', 'operation_ledger', 'attempt_evidence', 'attempt_feedback', 'trace_records',
        -- curator
        'curator_budgets', 'curator_actions', 'curator_payloads', 'curator_decisions',
        -- experience
        'experience_events', 'experience_knowledge_links', 'experience_run_summaries', 'ingestion_receipts',
        -- learning
        'detector_checkpoints', 'learning_candidates', 'candidate_signals', 'candidate_gap_links',
        'learning_candidate_drift', 'procedure_run_links', 'procedure_candidates', 'procedure_synthesis_receipts',
        -- lifecycle
        'knowledge_claims', 'claim_conflicts', 'knowledge_lifecycle_events', 'knowledge_withdrawals', 'review_tasks',
        -- execution replay
        'execution_datasets', 'execution_cases', 'gap_evaluation_links', 'execution_comparisons',
        'execution_trials', 'trial_checks', 'execution_reservations', 'execution_receipts',
        -- retention
        'erasure_requests'
    ]
    LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY workspace_isolation ON %I USING (workspace_id = current_setting(''akf.workspace_id'', true)) WITH CHECK (workspace_id = current_setting(''akf.workspace_id'', true))', t);
    END LOOP;
END $$;
