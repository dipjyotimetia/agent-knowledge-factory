package index_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// The allowlist is exactly the text-search configurations the PostgreSQL
// server of the test suite installs in pg_catalog, except the three that only
// PostgreSQL 19 installs, which an older server lacks. A server upgrade that
// adds or drops one fails here until the allowlist follows.
func TestTextSearchConfigsMatchServer(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	server := map[string]bool{}
	if err := admin.WithWorkspace(t.Context(), "", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT cfgname FROM pg_ts_config WHERE cfgnamespace = 'pg_catalog'::regnamespace`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			server[n] = true
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	allow := index.TextSearchConfigs()
	for n := range server {
		if !allow[n] {
			t.Errorf("server configuration %q is not in the allowlist", n)
		}
	}
	newIn19 := map[string]bool{"esperanto": true, "estonian": true, "polish": true}
	for n := range allow {
		if !server[n] && !newIn19[n] {
			t.Errorf("allowlisted configuration %q is not on the server", n)
		}
	}
}
