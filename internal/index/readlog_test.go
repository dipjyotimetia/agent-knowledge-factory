package index_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

// Reads are attributed to the reader in context and name the returned URIs,
// never item text.
func TestReadsAreAttributedInQueryLogs(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	const ws = "readlog-demo"
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	reset(t, ws)
	mustWorkspace(t, admin, postgres.Workspace{ID: ws, DisplayName: "Read log", KnowledgeRepo: "k", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	ctx := context.Background()
	if err := svc.Reindex(ctx, ws, "fixture-sha", root); err != nil {
		t.Fatal(err)
	}
	ctx = audit.WithReader(ctx, audit.Reader{Actor: "agent-7", Role: "agent", Client: "http"})
	hits, err := svc.Search(ctx, ws, "dedupe movement", "", 10)
	if err != nil || len(hits) == 0 {
		t.Fatalf("hits=%d err=%v", len(hits), err)
	}
	item, err := svc.Get(ctx, ws, hits[0].URI, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Published().LogQuery(ctx, ws, index.ReadLog{Operation: "context", Query: "token AKIAIOSFODNN7EXAMPLE", Count: 2, URIs: []string{item.URI, item.URI}}); err != nil {
		t.Fatal(err)
	}
	type logRow struct {
		op, query, actor, role, client string
		count                          int
		uris                           []string
	}
	var rows []logRow
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		r, err := tx.Query(ctx, `SELECT operation, query_redacted, actor, actor_role, client, result_count, item_uris
			FROM query_logs WHERE workspace_id=$1 ORDER BY created_at, operation DESC`, ws)
		if err != nil {
			return err
		}
		defer r.Close()
		for r.Next() {
			var l logRow
			if err := r.Scan(&l.op, &l.query, &l.actor, &l.role, &l.client, &l.count, &l.uris); err != nil {
				return err
			}
			rows = append(rows, l)
		}
		return r.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	byOp := map[string]logRow{}
	for _, l := range rows {
		if l.actor != "agent-7" || l.role != "agent" || l.client != "http" {
			t.Fatalf("unattributed read: %+v", l)
		}
		for _, u := range l.uris {
			if strings.Contains(u, " ") || !strings.HasPrefix(u, "kb://") {
				t.Fatalf("item_uris holds more than URIs: %+v", l)
			}
		}
		byOp[l.op] = l
	}
	if s := byOp["search"]; s.count != len(hits) || len(s.uris) != len(hits) || s.uris[0] != hits[0].URI {
		t.Fatalf("search log = %+v", s)
	}
	if g := byOp["get"]; g.query != "" || len(g.uris) != 1 || g.uris[0] != item.URI {
		t.Fatalf("get log = %+v", g)
	}
	if c := byOp["context"]; c.query != "[redacted]" || len(c.uris) != 1 {
		t.Fatalf("context log = %+v", c)
	}
}
