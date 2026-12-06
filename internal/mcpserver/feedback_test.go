package mcpserver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// recorder is a Reporter that records what the server passes to feedback.
type recorder struct {
	*gaps.Memory
	got       []domain.Feedback
	principal auth.Principal
	err       error
}

func (r *recorder) FeedbackAs(_ context.Context, fb domain.Feedback, p auth.Principal) (feedback.Ack, error) {
	if r.err != nil {
		return feedback.Ack{}, r.err
	}
	r.got, r.principal = append(r.got, fb), p
	return feedback.Ack{ID: "11111111-1111-1111-1111-111111111111", Status: feedback.StatusClassified}, nil
}

func feedbackSession(t *testing.T, rec *recorder) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := mcpserver.New(mcpserver.Deps{WorkspaceID: "banking-demo", AgentID: "qe", ActorID: "actor-x", Reader: fakeReader{}, Retrieval: fakeReader{}, Gaps: rec})
	left, right := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func validFeedback(extra map[string]any) map[string]any {
	args := map[string]any{"knowledge_uri": "kb://banking/events/movement-lifecycle", "revision": "fixture-sha", "observation": "The key is outdated: it should be eventId."}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// 29-C: the agent identity and role are the process binding. A tool call that
// names an actor, a role or another workspace is refused and reaches no store.
func Test29CMCPFeedbackIdentityIsTheProcessBinding(t *testing.T) {
	rec := &recorder{Memory: gaps.NewMemory()}
	session := feedbackSession(t, rec)
	ctx := context.Background()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge.submit_feedback", Arguments: validFeedback(map[string]any{"source_event_id": "evt-1", "scope": "task"})})
	if err != nil || res.IsError {
		t.Fatalf("submit: %v %+v", err, res)
	}
	text := contentText(t, res)
	if !strings.Contains(text, `"status":"classified"`) {
		t.Fatalf("acknowledgement = %s", text)
	}
	for _, leak := range []string{"kind", "authority", "actor", "scope"} {
		if strings.Contains(text, `"`+leak+`"`) {
			t.Errorf("acknowledgement exposes %q: %s", leak, text)
		}
	}
	if rec.principal.WorkspaceID != "banking-demo" || rec.principal.Role != auth.RoleAgent || rec.principal.ActorID != "actor-x" {
		t.Fatalf("principal = %+v", rec.principal)
	}
	if len(rec.got) != 1 || rec.got[0].SourceEventID != "evt-1" || rec.got[0].Scope != "task" || rec.got[0].WorkspaceID != "banking-demo" {
		t.Fatalf("feedback passed on: %+v", rec.got)
	}
	before := len(rec.got)
	for _, forged := range []map[string]any{{"actor_id": "someone-else"}, {"actor_role": "reviewer"}, {"role": "reviewer"}, {"authority": "reviewer-attested"}, {"workspace_id": "other"},
		{"channel": "pr-diff"}} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge.submit_feedback", Arguments: validFeedback(forged)})
		if err == nil && !res.IsError {
			t.Errorf("forged %v was accepted", forged)
		}
	}
	if len(rec.got) != before {
		t.Fatalf("a refused call reached the store: %d", len(rec.got)-before)
	}
}

func Test29CMCPFeedbackErrorsAreStableAndEchoNothing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&feedback.InputError{Code: feedback.CodeUnknownRelease}, "unknown_release"},
		{feedback.ErrSecret, "secret_detected"},
		{feedback.ErrConflict, "idempotency_conflict"},
		{errors.New("pq: connection refused to 10.0.0.5 with password hunter2"), "unavailable"},
	} {
		rec := &recorder{Memory: gaps.NewMemory(), err: tc.err}
		session := feedbackSession(t, rec)
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "knowledge.submit_feedback", Arguments: validFeedback(nil)})
		text := ""
		if err != nil {
			text = err.Error()
		} else {
			text = contentText(t, res)
			if !res.IsError {
				t.Fatalf("%v was not an error", tc.err)
			}
		}
		if !strings.Contains(text, tc.want) || strings.Contains(text, "hunter2") || strings.Contains(text, "10.0.0.5") {
			t.Errorf("%v -> %q", tc.err, text)
		}
	}
}
