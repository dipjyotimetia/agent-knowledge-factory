package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// TestEveryTenantTableHasTheWorkspacePolicy checks that every table with a
// workspace_id column has exactly one policy, workspace_isolation, for every
// command, whose USING and WITH CHECK are the workspace equality. Together with
// the forced-RLS check in internal/sources it makes a new tenant table that
// was left out of 008, or a policy that drifted, fail here.
func TestEveryTenantTableHasTheWorkspacePolicy(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	const want = "(workspace_id = current_setting('akf.workspace_id'::text, true))"
	var bad []string
	err := admin.WithWorkspace(context.Background(), "none", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT c.table_name, coalesce(string_agg(p.policyname || ':' || p.cmd || ':' || p.permissive || ':' ||
			       coalesce(p.qual, '') || ':' || coalesce(p.with_check, ''), ' | '), '')
			FROM information_schema.columns c
			JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
			LEFT JOIN pg_policies p ON p.schemaname = c.table_schema AND p.tablename = c.table_name
			WHERE c.table_schema = 'public' AND c.column_name = 'workspace_id'
			GROUP BY c.table_name
			ORDER BY c.table_name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var table, policies string
			if err := rows.Scan(&table, &policies); err != nil {
				return err
			}
			n++
			if policies != "workspace_isolation:ALL:PERMISSIVE:"+want+":"+want {
				bad = append(bad, table+" -> "+policies)
			}
		}
		if n < 70 {
			t.Errorf("only %d tenant tables found", n)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		t.Errorf("tenant table policy: %s", b)
	}
}

// TestWorkspaceSettingsAreLocalToTheTransaction checks the one-round-trip
// preamble: the workspace, the authorization tags and the statement timeout
// are set inside the transaction and gone after it.
func TestWorkspaceSettingsAreLocalToTheTransaction(t *testing.T) {
	ctx := context.Background()
	db, err := postgres.OpenWith(ctx, appDatabaseURL(), postgres.Options{MaxConns: 1, StatementTimeout: 1500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	var session string
	if err := db.WithWorkspace(postgres.WithStatementTimeout(ctx, 0), "ws-a", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&session)
	}); err != nil {
		t.Fatal(err)
	}
	read := func(name string, fn func(ctx context.Context, id string, f func(context.Context, pgx.Tx) error) error) {
		var ws, tags, timeout string
		err := fn(postgres.WithAuthzTags(ctx, []string{"b", "a"}), "ws-a", func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT current_setting('akf.workspace_id'), current_setting('akf.authz_tags'), current_setting('statement_timeout')`).Scan(&ws, &tags, &timeout)
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if ws != "ws-a" || tags == "" || timeout != "1500ms" {
			t.Errorf("%s: workspace %q tags %q timeout %q", name, ws, tags, timeout)
		}
	}
	read("WithWorkspace", db.WithWorkspace)
	read("WithWorkspaceRead", db.WithWorkspaceRead)
	read("WithWorkspaceSnapshot", func(ctx context.Context, id string, f func(context.Context, pgx.Tx) error) error {
		return db.WithWorkspaceSnapshot(ctx, id, 1500*time.Millisecond, f)
	})
	// With no timeout the session's value is kept, and nothing leaks out of
	// the transaction into the next one on the same connection.
	var ws, timeout string
	if err := db.WithWorkspace(postgres.WithStatementTimeout(ctx, 0), "ws-b", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT current_setting('akf.workspace_id'), current_setting('statement_timeout')`).Scan(&ws, &timeout)
	}); err != nil {
		t.Fatal(err)
	}
	if ws != "ws-b" || timeout != session {
		t.Errorf("no-timeout transaction: workspace %q timeout %q, session %q", ws, timeout, session)
	}
}
