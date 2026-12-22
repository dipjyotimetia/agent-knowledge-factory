package mcpserver_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 33-D: over MCP a withdrawn item is in no search result, cannot be fetched and
// cannot be read as a resource, while a neighbour is unaffected. The overlay is
// evaluated in the same statement as the read, so no tool needs to remember it.
func Test33DMCPDoesNotServeAWithdrawnItem(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws := "mcp-lc-" + uuid.NewString()
	root := t.TempDir()
	for name, body := range map[string]string{
		"index.md": "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://lc\n---\n# LC\n",
		"bad.md":   "---\ntype: Note\ntitle: Ledger rule\nstatus: stable\n---\n\nThe ledger rule says retry forever.\n",
		"good.md":  "---\ntype: Note\ntitle: Ledger note\nstatus: stable\n---\n\nThe ledger note says retry twice.\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "k", KnowledgeRoot: root}); err != nil {
		t.Fatal(err)
	}
	knowledge := index.NewFixture(t, app)
	if err := knowledge.Reindex(ctx, ws, "mcp-lc-sha", root); err != nil {
		t.Fatal(err)
	}
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: ws, AgentID: "qe", Reader: knowledge.Published(), Retrieval: publicRetrieval(knowledge), Gaps: gaps.NewMemory()})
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
	search := func() string {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_search", Arguments: map[string]any{"query": "ledger"}})
		if err != nil || res.IsError {
			t.Fatalf("search: %v %+v", err, res)
		}
		return contentText(t, res)
	}
	if text := search(); !strings.Contains(text, "kb://lc/bad") || !strings.Contains(text, "kb://lc/good") {
		t.Fatalf("before: %s", text)
	}
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,content_digest,withdrawn_by,generation_after)
			VALUES($1,gen_random_uuid(),'kb://lc/bad','incident','','ops',1)`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if text := search(); strings.Contains(text, "kb://lc/bad") || !strings.Contains(text, "kb://lc/good") {
		t.Fatalf("after: %s", text)
	}
	if got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_get", Arguments: map[string]any{"uri": "kb://lc/bad"}}); err == nil && !got.IsError {
		t.Fatalf("a withdrawn item was fetched: %+v", got)
	}
	if res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "kb://lc/bad"}); err == nil && len(res.Contents) > 0 && strings.Contains(res.Contents[0].Text, "retry forever") {
		t.Fatalf("a withdrawn item was read as a resource: %+v", res)
	}
	if got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_get", Arguments: map[string]any{"uri": "kb://lc/good"}}); err != nil || got.IsError {
		t.Fatalf("an unaffected item: %v %+v", err, got)
	}
}
