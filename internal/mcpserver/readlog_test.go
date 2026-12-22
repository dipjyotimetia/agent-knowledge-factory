package mcpserver_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP search and get are attributed in query_logs to the credential's actor.
func TestMCPReadsAreAttributed(t *testing.T) {
	ctx := context.Background()
	const ws = "mcp-readlog"
	admin, app := testutil.OpenMigrated(t)
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, stmt := range []string{
		"DELETE FROM query_logs WHERE workspace_id=$1", "DELETE FROM knowledge_search_index WHERE workspace_id=$1",
		"DELETE FROM knowledge_items WHERE workspace_id=$1", "DELETE FROM workspaces WHERE id=$1",
	} {
		if _, err := pool.Exec(ctx, stmt, ws); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"index.md":       "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://rl\n---\n# RL\n",
		"notes/limit.md": "---\ntype: Note\ntitle: Retail limit\nstatus: stable\n---\n\nThe retail daily limit is 10,000 AUD.\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: "mcp", KnowledgeRepo: "k", KnowledgeRoot: root}); err != nil {
		t.Fatal(err)
	}
	knowledge := index.NewFixture(t, app)
	if err := knowledge.Reindex(ctx, ws, "rl-sha", root); err != nil {
		t.Fatal(err)
	}
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: ws, AgentID: "qe", ActorID: "mcp-actor", Reader: knowledge.Published(), Retrieval: publicRetrieval(knowledge), Gaps: gaps.NewMemory()})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for _, call := range []*mcp.CallToolParams{
		{Name: "knowledge_search", Arguments: map[string]any{"query": "retail daily limit"}},
		{Name: "knowledge_get", Arguments: map[string]any{"uri": "kb://rl/notes/limit"}},
	} {
		res, err := session.CallTool(ctx, call)
		if err != nil || res.IsError {
			t.Fatalf("%s err=%v %+v", call.Name, err, res)
		}
	}
	got := map[string]bool{}
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT operation, actor, actor_role, client, item_uris FROM query_logs WHERE workspace_id=$1`, ws)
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
			if actor != "mcp-actor" || role != "agent" || client != "mcp" || len(uris) != 1 || uris[0] != "kb://rl/notes/limit" {
				t.Errorf("%s logged as %q/%q/%q %v", op, actor, role, client, uris)
			}
			got[op] = true
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if !got["search"] || !got["get"] {
		t.Fatalf("logged operations = %v", got)
	}
}
