package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// Search, context and get over HTTP are attributed in query_logs to the
// credential's actor, with the returned URIs.
func TestHTTPReadsAreAttributed(t *testing.T) {
	r := newHTTPRig(t, retrieval.ModeSections, true)
	r.reindex("h1", httpTree())
	if rec := r.do(http.MethodGet, "/v1/search?q="+url.QueryEscape("retail daily limit"), "agent-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("search %d: %s", rec.Code, rec.Body.String())
	}
	body, _ := json.Marshal(map[string]any{"query": "money.amount"})
	if rec := r.do(http.MethodPost, "/v1/context", "agent-token", body); rec.Code != http.StatusOK {
		t.Fatalf("context %d: %s", rec.Code, rec.Body.String())
	}
	if rec := r.do(http.MethodGet, "/v1/knowledge?uri="+url.QueryEscape("kb://h/limits"), "agent-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("get %d: %s", rec.Code, rec.Body.String())
	}
	_, app := testutil.OpenMigrated(t)
	got := map[string][]string{}
	if err := app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT operation, actor, actor_role, client, item_uris FROM query_logs WHERE workspace_id=$1`, r.ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var op, actor, role, client string
			var uris []string
			if err := rows.Scan(&op, &actor, &role, &client, &uris); err != nil {
				return err
			}
			if actor != "agent-actor" || role != "agent" || client != "http" {
				t.Errorf("%s attributed to %q/%q/%q", op, actor, role, client)
			}
			got[op] = uris
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"search", "context", "get"} {
		if len(got[op]) == 0 {
			t.Fatalf("%s read has no logged URIs: %v", op, got)
		}
	}
}
