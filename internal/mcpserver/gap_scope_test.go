package mcpserver_test

import "testing"

// An agent reads only the gaps it filed: another agent of the same workspace
// gets the same "not found" as for a missing id.
func TestGapStatusIsScopedToTheCallingActor(t *testing.T) {
	r := newRig(t, nil)
	owner, other := r.connect(r.token("agent-a")), r.connect(r.token("agent-a2"))
	rep, err := callTool(t, owner, "knowledge.report_gap", map[string]any{
		"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s",
		"observed": "o", "expected": "e", "client_event_id": "scoped-gap"})
	if err != nil || rep.IsError {
		t.Fatalf("report: %v", err)
	}
	id := structuredString(t, rep, "id")
	if res, err := callTool(t, owner, "knowledge.get_gap_status", map[string]any{"gap_id": id}); err != nil || res.IsError {
		t.Fatalf("owner could not read its own gap: %v", err)
	}
	res, err := callTool(t, other, "knowledge.get_gap_status", map[string]any{"gap_id": id})
	if err == nil && !res.IsError {
		t.Fatalf("another agent read the gap: %s", toolText(t, res))
	}
}
