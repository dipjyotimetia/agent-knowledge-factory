package mcpserver_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpPage = `---
type: DataAccess
title: Read movement lifecycle events
description: How to read movement lifecycle events.
status: stable
sources:
  - id: contract-src
    resource: https://github.com/acme/contracts/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/movement.avsc
data_access:
  schema_version: 1
  id: movement-lifecycle-events
  domain: payments
  owner: payments-platform
  provider: kafka
  source_ref: {connection_id: banking-contracts, resource_id: movement.lifecycle.v2}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: payments-read-policy
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: movement-lifecycle-avro, revision: fixture-revision, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [contract-src]
  last_reviewed: 2026-11-24
  review_due: 2036-11-24
---

# Read movement lifecycle events
`

// 32-D: over MCP, search takes the data-access type filter and get returns the
// Markdown with a separate typed data_access field, the active revision and the
// provenance. The tool list is unchanged: reading a contract is not a tool call.
func Test32DMCPSearchFilterAndGetReturnStructuredContract(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, table := range []string{"query_logs", "knowledge_search_index", "knowledge_items"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE workspace_id=$1", "mcp-da"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, "DELETE FROM workspaces WHERE id=$1", "mcp-da"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"index.md": "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://da\n---\n# DA\n",
		"data-access/payments/movement-lifecycle-events.md": mcpPage,
		"notes/plain.md": "---\ntype: Note\ntitle: Movement lifecycle events note\nstatus: stable\n---\n\nMovement lifecycle events are described elsewhere.\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "mcp-da", DisplayName: "mcp", KnowledgeRepo: "k", KnowledgeRoot: root}); err != nil {
		t.Fatal(err)
	}
	knowledge := index.NewFixture(t, app)
	if err := knowledge.Reindex(ctx, "mcp-da", "mcp-sha", root); err != nil {
		t.Fatal(err)
	}
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: "mcp-da", AgentID: "qe", Reader: knowledge.Published(), Retrieval: publicRetrieval(knowledge), Gaps: gaps.NewMemory()})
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

	listed, err := session.ListTools(ctx, nil)
	if err != nil || len(listed.Tools) != 8 {
		t.Fatalf("tools = %d err=%v", len(listed.Tools), err)
	}
	for _, tool := range listed.Tools {
		if tool.Name == "knowledge_search" {
			raw, _ := json.Marshal(tool)
			if !strings.Contains(string(raw), "data-access") {
				t.Fatalf("the search tool does not describe the data-access filter: %s", raw)
			}
		}
	}
	found, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_search", Arguments: map[string]any{"query": "movement lifecycle events", "type": "data-access"}})
	if err != nil || found.IsError {
		t.Fatalf("search err=%v %+v", err, found)
	}
	text := contentText(t, found)
	if !strings.Contains(text, "kb://da/data-access/payments/movement-lifecycle-events") || strings.Contains(text, "notes/plain") {
		t.Fatalf("typed search = %s", text)
	}
	got, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge_get", Arguments: map[string]any{"uri": "kb://da/data-access/payments/movement-lifecycle-events"}})
	if err != nil || got.IsError {
		t.Fatalf("get err=%v %+v", err, got)
	}
	var item struct {
		Revision   string   `json:"revision"`
		Body       string   `json:"body"`
		Sources    []string `json:"sources"`
		DataAccess struct {
			ID     string `json:"id"`
			Access struct {
				Tool string `json:"tool"`
				Mode string `json:"mode"`
			} `json:"access"`
			Notice string `json:"notice"`
		} `json:"data_access"`
	}
	raw, err := json.Marshal(got.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	if item.Revision != "mcp-sha" || item.DataAccess.ID != "movement-lifecycle-events" || item.DataAccess.Access.Tool != "kafka.consume" ||
		item.DataAccess.Access.Mode != "read-only" || item.DataAccess.Notice == "" || len(item.Sources) != 1 || !strings.Contains(item.Body, "Read movement lifecycle events") {
		t.Fatalf("get = %s", raw)
	}
	// The Markdown resource stays Markdown.
	res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "kb://da/data-access/payments/movement-lifecycle-events"})
	if err != nil || len(res.Contents) != 1 || strings.Contains(res.Contents[0].Text, "kafka.consume") {
		t.Fatalf("resource = %+v err=%v", res, err)
	}
}
