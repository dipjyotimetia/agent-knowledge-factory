-- Removes the workspaces the banking showcase created, and nothing else.
--
-- A showcase run creates workspaces whose id starts with "demo-v2-" and, unless
-- AKF_DEMO_KEEP=1, removes them itself. Run this by hand only to clean up after a
-- run that was killed. It needs the installer (superuser) connection because the
-- tables are append-only and row-level security is forced, so it disables
-- triggers for its own transaction. It refuses to touch any other workspace.
--
--   psql "$AKF_TEST_ADMIN_DSN" -v ON_ERROR_STOP=1 -f examples/banking/showcase/teardown.sql
BEGIN;
SET LOCAL session_replication_role = replica;
DO $$
DECLARE
    ws text;
    t text;
BEGIN
    FOR ws IN SELECT id FROM workspaces WHERE id LIKE 'demo-v2-%' LOOP
        FOR t IN SELECT c.table_name FROM information_schema.columns c
                 JOIN information_schema.tables x ON x.table_schema = c.table_schema AND x.table_name = c.table_name AND x.table_type = 'BASE TABLE'
                 WHERE c.table_schema = 'public' AND c.column_name = 'workspace_id' AND c.table_name <> 'workspaces'
        LOOP
            EXECUTE format('DELETE FROM %I WHERE workspace_id = $1', t) USING ws;
        END LOOP;
        DELETE FROM workspaces WHERE id = ws;
        RAISE NOTICE 'removed demo workspace %', ws;
    END LOOP;
END $$;
COMMIT;
