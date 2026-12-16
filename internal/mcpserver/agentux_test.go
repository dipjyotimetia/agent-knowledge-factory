package mcpserver_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func localSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpserver.New(mcpserver.Deps{
		WorkspaceID: "banking-demo", AgentID: "qe", Reader: fakeReader{}, Retrieval: fakeReader{},
		Gaps: gaps.NewMemory(), NoCurator: true,
	})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func structured(t *testing.T, res *mcp.CallToolResult, into any) {
	t.Helper()
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
}

// The server tells a client how to use it, and marks which tools only read.
func TestInstructionsAndAnnotations(t *testing.T) {
	s := stdioSession(t, nil)
	if got := s.InitializeResult().Instructions; !strings.Contains(got, "knowledge_context") || !strings.Contains(got, "untrusted") {
		t.Fatalf("instructions = %q", got)
	}
	listed, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	reads := map[string]bool{"knowledge_search": true, "knowledge_context": true, "knowledge_get": true, "knowledge_list": true,
		"knowledge_get_gap_status": true, "knowledge_list_gaps": true}
	for _, tool := range listed.Tools {
		if strings.Contains(tool.Name, ".") {
			t.Errorf("%s: a dot is refused by some clients and model APIs", tool.Name)
		}
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != reads[tool.Name] {
			t.Errorf("%s annotations = %+v", tool.Name, tool.Annotations)
		}
	}
}

// A model need not invent run IDs or idempotency keys: the same report sent
// twice with none carries the same derived key, so the store records it once.
func TestReportGapDefaultsAndIdempotency(t *testing.T) {
	s := stdioSession(t, nil)
	args := map[string]any{"category": "missing-knowledge", "summary": "no refund events page", "observed": "search found nothing", "expected": "a refund page"}
	var first, second struct {
		ID     string `json:"id"`
		Report struct {
			AgentRunID    string `json:"agent_run_id"`
			TaskKind      string `json:"task_kind"`
			ClientEventID string `json:"client_event_id"`
		} `json:"report"`
	}
	for _, into := range []any{&first, &second} {
		res, err := callTool(t, s, "knowledge_report_gap", args)
		if err != nil || res.IsError {
			t.Fatalf("report: %v %s", err, toolText(t, res))
		}
		structured(t, res, into)
	}
	// The store dedupes on client_event_id; the derived key is stable.
	if first.ID == "" || first.Report.ClientEventID != second.Report.ClientEventID {
		t.Fatalf("keys %q %q", first.Report.ClientEventID, second.Report.ClientEventID)
	}
	if !strings.HasPrefix(first.Report.AgentRunID, "stdio-") || first.Report.TaskKind != "unspecified" || !strings.HasPrefix(first.Report.ClientEventID, "auto-") {
		t.Fatalf("defaults = %+v", first.Report)
	}
}

// A schema failure names the declared field and a fixed reason.
func TestSchemaErrorNamesTheField(t *testing.T) {
	s := stdioSession(t, nil)
	res, err := callTool(t, s, "knowledge_report_gap", map[string]any{"category": "missing-knowledge", "observed": "o", "expected": "e"})
	if err != nil || !res.IsError {
		t.Fatalf("accepted: %v", err)
	}
	if text := toolText(t, res); !strings.HasSuffix(text, ": field=summary reason=required") {
		t.Fatalf("text = %q", text)
	}
}

// Local mode records a gap and says no investigation runs.
func TestLocalModeReceiptSaysNotRun(t *testing.T) {
	s := localSession(t)
	res, err := callTool(t, s, "knowledge_report_gap", validReport("local-1"))
	if err != nil || res.IsError {
		t.Fatalf("report: %v %s", err, toolText(t, res))
	}
	var receipt struct {
		Investigation string `json:"investigation"`
		Note          string `json:"note"`
	}
	structured(t, res, &receipt)
	if receipt.Investigation != "not_run" || !strings.Contains(receipt.Note, "kfactory gaps list") {
		t.Fatalf("receipt = %+v", receipt)
	}
}

// The text a model reads is compact Markdown with the notice and the
// knowledge text fenced; the typed result stays in structured content.
func TestReadsRenderCompactText(t *testing.T) {
	s := stdioSession(t, nil)
	res, err := callTool(t, s, "knowledge_search", map[string]any{"query": "dedupe key"})
	if err != nil || res.IsError {
		t.Fatalf("search: %v", err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{"untrusted reference data", "kb://banking/events/movement-lifecycle", "<<<UNTRUSTED snippet ", "<<<END "} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "ranking_version") {
		t.Fatalf("text carries the envelope:\n%s", text)
	}
	var out struct {
		UntrustedContent bool `json:"untrusted_content"`
	}
	structured(t, res, &out)
	if !out.UntrustedContent {
		t.Fatal("structured content lost its marker")
	}
}
