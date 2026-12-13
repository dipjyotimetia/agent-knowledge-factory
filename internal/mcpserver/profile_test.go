package mcpserver_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The retrieval-only profile refuses gap reports and feedback with a stable
// code, before anything is stored, and keeps the read tools.
func TestRetrievalOnlyRefusesGapReportsAndFeedback(t *testing.T) {
	ctx := context.Background()
	memory := gaps.NewMemory()
	server := mcpserver.New(mcpserver.Deps{
		WorkspaceID: "banking-demo", AgentID: "qe", Reader: fakeReader{}, Retrieval: fakeReader{},
		Gaps: memory, RetrievalOnly: true,
		Start: func(context.Context, string) error { t.Fatal("curation started in retrieval-only"); return nil },
	})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	want := "profile_disabled: this deployment is retrieval-only; gap reports and feedback need the full factory"
	res, err := callTool(t, s, "knowledge.report_gap", validReport("r1"))
	if err != nil || !res.IsError || toolText(t, res) != want {
		t.Fatalf("report_gap = %v %q", err, toolText(t, res))
	}
	res, err = callTool(t, s, "knowledge.submit_feedback", validFeedback(nil))
	if err != nil || !res.IsError || toolText(t, res) != want {
		t.Fatalf("submit_feedback = %v %q", err, toolText(t, res))
	}
	// Reads are not refused by the profile.
	res, err = callTool(t, s, "knowledge.list_gaps", map[string]any{})
	if err != nil || (res.IsError && strings.HasPrefix(toolText(t, res), "profile_disabled")) {
		t.Fatalf("list_gaps = %v %q", err, toolText(t, res))
	}
}
