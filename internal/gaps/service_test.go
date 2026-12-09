package gaps_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDedupeIdempotencySecretAndTransition(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	resetGaps(t, "banking-demo", "other-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "other-demo", DisplayName: "Other", KnowledgeRepo: "other"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	first := sampleReport("agent-a-event")
	a, err := svc.Report(ctx, first, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != domain.StateNew {
		t.Fatalf("state = %s", a.State)
	}
	again, err := svc.Report(ctx, first, "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != a.ID {
		t.Fatalf("idempotent id = %s want %s", again.ID, a.ID)
	}
	second := sampleReport("agent-b-event")
	b, err := svc.Report(ctx, second, "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	if b.State != domain.StateDuplicate || b.CanonicalID != a.ID {
		t.Fatalf("duplicate = %+v", b)
	}
	canonical, related, err := svc.Linked(ctx, "banking-demo", b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canonical.ID != a.ID || len(related) != 1 || related[0].ID != b.ID {
		t.Fatalf("canonical=%s related=%+v", canonical.ID, related)
	}
	if _, err := svc.Status(ctx, "other-demo", a.ID); err == nil {
		t.Fatal("other workspace read the banking gap")
	}
	triaged, err := svc.Transition(ctx, "banking-demo", a.ID, domain.StateTriaged, "curator", "queued")
	if err != nil || triaged.State != domain.StateTriaged {
		t.Fatalf("triage = %+v err=%v", triaged, err)
	}
	if _, err := svc.Transition(ctx, "banking-demo", a.ID, domain.StatePublished, "curator", "skip"); err == nil {
		t.Fatal("illegal transition succeeded")
	}
	events, err := svc.Events(ctx, "banking-demo", a.ID)
	if err != nil || len(events) < 2 {
		t.Fatalf("events = %+v err=%v", events, err)
	}

	secret := sampleReport("secret-event")
	secret.Observed = "leaked AKIAIOSFODNN7EXAMPLE in the trace"
	if _, err := svc.Report(ctx, secret, "agent-a"); !errors.Is(err, gaps.ErrSecret) {
		t.Fatalf("secret err = %v", err)
	}
	slack := sampleReport("slack-secret-event")
	slack.Observed = "posted xoxb-" + strings.Repeat("a", 12) + " in the channel"
	if _, err := svc.Report(ctx, slack, "agent-a"); !errors.Is(err, gaps.ErrSecret) {
		t.Fatalf("slack secret err = %v", err)
	}
	found, err := auditContains(ctx, app, "banking-demo", "AKIAIOSFODNN7EXAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatal("audit stored the secret")
	}
}

func TestConcurrentDuplicate(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	resetGaps(t, "banking-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	var wg sync.WaitGroup
	ids := make([]string, 2)
	errs := make([]error, 2)
	for i, agent := range []string{"agent-a", "agent-b"} {
		wg.Add(1)
		go func(i int, agent string) {
			defer wg.Done()
			report := sampleReport(agent + "-race")
			gap, err := svc.Report(ctx, report, agent)
			ids[i] = gap.ID
			errs[i] = err
		}(i, agent)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	states := map[string]int{}
	for _, id := range ids {
		gap, err := svc.Status(ctx, "banking-demo", id)
		if err != nil {
			t.Fatal(err)
		}
		states[gap.State]++
	}
	if states[domain.StateNew] != 1 || states[domain.StateDuplicate] != 1 {
		t.Fatalf("states = %v", states)
	}
}

func TestAgentSeesOnlyItsGapsAndSharedCanonical(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	resetGaps(t, "banking-demo")
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: "banking-demo", DisplayName: "Banking", KnowledgeRepo: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	svc := gaps.NewService(app)
	alice := auth.Principal{WorkspaceID: "banking-demo", Role: auth.RoleAgent, ActorID: "alice"}
	bob := auth.Principal{WorkspaceID: "banking-demo", Role: auth.RoleAgent, ActorID: "bob"}
	aliceOnly := sampleReport("alice-only")
	aliceOnly.Observed = "alice private observation about the guide"
	bobOnly := sampleReport("bob-only")
	bobOnly.Observed = "bob private observation about the guide"
	sharedA := sampleReport("shared-a")
	sharedB := sampleReport("shared-b")
	aGap, err := svc.ReportAs(ctx, aliceOnly, "ignored", alice)
	if err != nil {
		t.Fatal(err)
	}
	bGap, err := svc.ReportAs(ctx, bobOnly, "ignored", bob)
	if err != nil {
		t.Fatal(err)
	}
	canon, err := svc.ReportAs(ctx, sharedA, "ignored", alice)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := svc.ReportAs(ctx, sharedB, "ignored", bob)
	if err != nil {
		t.Fatal(err)
	}
	if dup.CanonicalID != canon.ID {
		t.Fatalf("canonical %s dup %+v", canon.ID, dup)
	}
	aliceIDs := idsOf(t, svc, "actor:alice")
	bobIDs := idsOf(t, svc, "actor:bob")
	if !containsAll(aliceIDs, aGap.ID, canon.ID) || contains(aliceIDs, bGap.ID) {
		t.Fatalf("alice sees %v", aliceIDs)
	}
	if !containsAll(bobIDs, bGap.ID, dup.ID, canon.ID) || contains(bobIDs, aGap.ID) {
		t.Fatalf("bob sees %v", bobIDs)
	}
	if _, err := svc.StatusForAgent(ctx, "banking-demo", aGap.ID, "actor:bob"); !errors.Is(err, gaps.ErrNotFound) {
		t.Fatalf("bob read alice gap: %v", err)
	}
	got, err := svc.StatusForAgent(ctx, "banking-demo", canon.ID, "actor:bob")
	if err != nil || got.ID != canon.ID {
		t.Fatalf("bob canonical %+v %v", got, err)
	}
	// Bob reads the state of alice's canonical gap, never her report text,
	// run ID or idempotency key.
	if got.State != canon.State || got.Report.Summary != "" || got.Report.Observed != "" || got.Report.Expected != "" ||
		got.Report.AgentRunID != "" || got.Report.ClientEventID != "" || got.Report.TaskKind != "" ||
		len(got.Report.KnowledgeRefs) != 0 || got.Report.Category != canon.Report.Category {
		t.Fatalf("bob read alice's report text: %+v", got.Report)
	}
	items, err := svc.ListForAgent(ctx, "banking-demo", "actor:bob", experience.Cursor{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		switch item.ID {
		case canon.ID:
			if item.Report.Summary != "" || item.Report.Observed != "" || item.Report.ClientEventID != "" {
				t.Fatalf("listed canonical carries alice's text: %+v", item.Report)
			}
		case dup.ID:
			if item.Report.Observed != sharedB.Observed || item.Report.ClientEventID != sharedB.ClientEventID {
				t.Fatalf("bob's own duplicate lost its text: %+v", item.Report)
			}
		}
	}
	// Alice still reads her own canonical gap in full.
	if own, err := svc.StatusForAgent(ctx, "banking-demo", canon.ID, "actor:alice"); err != nil || own.Report.Summary != sharedA.Summary {
		t.Fatalf("alice canonical %+v %v", own.Report, err)
	}
}

func idsOf(t *testing.T, svc *gaps.Service, agent string) []string {
	t.Helper()
	items, err := svc.ListForAgent(t.Context(), "banking-demo", agent, experience.Cursor{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func containsAll(ids []string, want ...string) bool {
	for _, id := range want {
		if !contains(ids, id) {
			return false
		}
	}
	return true
}

func contains(ids []string, id string) bool {
	return slices.Contains(ids, id)
}

func sampleReport(eventID string) domain.GapReport {
	return domain.GapReport{
		WorkspaceID:   "banking-demo",
		AgentRunID:    "run-" + eventID,
		TaskKind:      "integration-testing",
		Category:      domain.CategoryStaleInstruction,
		Summary:       "The movement-event dedupe guide is incorrect",
		Observed:      "The authoritative event contract uses eventId for deduplication",
		Expected:      "The retrieved guide identifies a different key",
		KnowledgeRefs: []string{"kb://banking/events/movement-lifecycle"},
		ClientEventID: eventID,
		Severity:      "medium",
	}
}

func resetGaps(t *testing.T, ids ...string) {
	t.Helper()
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, testutil.AdminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, id := range ids {
		for _, table := range []string{
			"query_logs", "knowledge_search_index", "knowledge_items", "webhook_deliveries", "audit_events",
			"feedback", "evidence_links", "gap_events", "validation_runs", "evaluation_runs",
			"evaluation_cases", "proposals", "gap_retrieval_cases", "gap_evaluation_links", "gap_reports", "agent_runs", "source_snapshots",
			"source_connections", "workspaces",
		} {
			query := "DELETE FROM " + table + " WHERE workspace_id = $1"
			if table == "workspaces" {
				query = "DELETE FROM workspaces WHERE id = $1"
			}
			if _, err := pool.Exec(ctx, query, id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// 29-C/29-F: the intake service stores feedback for the authenticated
// principal.
func Test29GapsServiceFeedbackUsesThePrincipal(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	resetGaps(t, "feedback-intake", "feedback-intake-b")
	for _, id := range []string{"feedback-intake", "feedback-intake-b"} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id, KnowledgeRepo: "k", PublishedSHA: "abc12345"}); err != nil {
			t.Fatal(err)
		}
	}
	svc := gaps.NewService(app)
	fb := domain.Feedback{WorkspaceID: "feedback-intake", KnowledgeURI: "kb://banking/events/movement-lifecycle", Revision: "abc12345",
		Observation: "The documented key is outdated: it should be eventId.", SourceEventID: "k-1"}
	alice := auth.Principal{WorkspaceID: "feedback-intake", Role: auth.RoleAgent, ActorID: "alice"}
	first, err := svc.FeedbackAs(ctx, fb, alice)
	if err != nil || first.Status != feedback.StatusClassified {
		t.Fatalf("submit: %+v %v", first, err)
	}
	if again, err := svc.FeedbackAs(ctx, fb, alice); err != nil || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if _, err := svc.FeedbackAs(ctx, fb, auth.Principal{WorkspaceID: "feedback-intake-b", Role: auth.RoleAgent, ActorID: "alice"}); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("a credential of another workspace stored feedback: %v", err)
	}
	// A secret keeps both error identities and stores nothing.
	secret := fb
	secret.SourceEventID, secret.Observation = "k-2", "token is AKIAABCDEFGHIJKLMNOP"
	if _, err := svc.FeedbackAs(ctx, secret, alice); !errors.Is(err, gaps.ErrSecret) || !errors.Is(err, feedback.ErrSecret) {
		t.Fatalf("secret: %v", err)
	}
	if found, err := auditContains(ctx, app, "feedback-intake", "AKIAABCDEFGHIJKLMNOP"); err != nil || found {
		t.Fatalf("the secret reached the audit chain: %v %v", found, err)
	}
	// The global queries are gone. There is no way to read or consume the
	// workspace's observations as a group.
	if _, ok := any(svc).(interface {
		UnreadFeedback(context.Context, string) ([]string, error)
	}); ok {
		t.Fatal("UnreadFeedback is back")
	}
	if _, ok := any(svc).(interface {
		ConsumeFeedback(context.Context, string) error
	}); ok {
		t.Fatal("ConsumeFeedback is back")
	}
}

// auditContains reports whether any audit payload in the workspace contains
// needle. It proves a secret was not stored.
func auditContains(ctx context.Context, db *postgres.DB, workspaceID, needle string) (bool, error) {
	var n int
	err := db.WithWorkspace(ctx, workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE details::text LIKE '%' || $1 || '%'`, needle).Scan(&n)
	})
	return n > 0, err
}
