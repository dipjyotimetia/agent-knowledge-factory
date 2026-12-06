package index_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// The allowlist is exactly the text-search configurations the PostgreSQL
// server of the test suite installs in pg_catalog. A server upgrade that adds
// or drops one fails here until the allowlist follows.
func TestTextSearchConfigsMatchServer(t *testing.T) {
	admin, _ := testutil.OpenMigrated(t)
	server := map[string]bool{}
	if err := admin.WithWorkspace(context.Background(), "", func(ctx context.Context, tx pgx.Tx) error {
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
	for n := range allow {
		if !server[n] {
			t.Errorf("allowlisted configuration %q is not on the server", n)
		}
	}
}
