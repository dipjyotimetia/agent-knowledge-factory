package gaps_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func newStatusWorkspace(t *testing.T) (*postgres.DB, *gaps.Service, string) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "gst-" + uuid.NewString()[:8]
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	return admin, gaps.NewService(app), ws
}

func reportIn(ws, event string) domain.GapReport {
	r := sampleReport(event)
	r.WorkspaceID = ws
	r.Observed += " " + event // distinct signatures: no duplicate linking
	return r
}

// One helper derives the agent key for write and read. A credential without a
// stable actor has none unless the caller names a trusted fallback.
func TestAgentKeyIsTheOneIdentityOfWriteAndRead(t *testing.T) {
	if k, err := gaps.AgentKey(auth.Principal{ActorID: "alice"}, "stdio"); err != nil || k != "actor:alice" {
		t.Fatalf("actor key %q %v", k, err)
	}
	if k, err := gaps.AgentKey(auth.Principal{}, "stdio"); err != nil || k != "stdio" {
		t.Fatalf("fallback key %q %v", k, err)
	}
	if _, err := gaps.AgentKey(auth.Principal{}, ""); !errors.Is(err, gaps.ErrActorRequired) {
		t.Fatalf("no actor, no fallback: %v", err)
	}
	if _, err := gaps.AgentKey(auth.Principal{}, "actor:mallory"); err == nil {
		t.Fatal("a fallback cannot claim an actor namespace")
	}
	_, svc, ws := newStatusWorkspace(t)
	if _, err := svc.ReportAs(t.Context(), reportIn(ws, "e1"), "", auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent}); !errors.Is(err, gaps.ErrActorRequired) {
		t.Fatalf("an actorless report without a fallback was stored: %v", err)
	}
}

// A malformed id is not found, never a database error.
func TestMalformedGapIDIsNotFound(t *testing.T) {
	_, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	for _, id := range []string{"not-a-uuid", "", "1", uuid.NewString() + "x"} {
		if _, err := svc.Status(ctx, ws, id); !errors.Is(err, gaps.ErrNotFound) {
			t.Fatalf("Status(%q): %v", id, err)
		}
		if _, err := svc.StatusForAgent(ctx, ws, id, "actor:a"); !errors.Is(err, gaps.ErrNotFound) {
			t.Fatalf("StatusForAgent(%q): %v", id, err)
		}
		if _, err := svc.Transition(ctx, ws, id, "triaged", "curator", "check"); !errors.Is(err, gaps.ErrNotFound) {
			t.Fatalf("Transition(%q): %v", id, err)
		}
		if _, err := svc.Events(ctx, ws, id); !errors.Is(err, gaps.ErrNotFound) {
			t.Fatalf("Events(%q): %v", id, err)
		}
		if _, _, err := svc.Linked(ctx, ws, id); !errors.Is(err, gaps.ErrNotFound) {
			t.Fatalf("Linked(%q): %v", id, err)
		}
	}
}

// The list is paged newest first on (created_at, id), bounded, and an agent
// pages only its own gaps.
func TestGapListPagesWithACursor(t *testing.T) {
	_, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	alice := auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"}
	var filed []string
	for _, e := range []string{"a", "b", "c"} {
		g, err := svc.ReportAs(ctx, reportIn(ws, e), "", alice)
		if err != nil {
			t.Fatal(err)
		}
		filed = append(filed, g.ID)
	}
	if _, err := svc.ReportAs(ctx, reportIn(ws, "bob"), "", auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "bob"}); err != nil {
		t.Fatal(err)
	}
	var seen []string
	var after experience.Cursor
	for range 5 {
		page, err := svc.ListForAgent(ctx, ws, "actor:alice", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range page {
			seen = append(seen, g.ID)
			if g.CreatedAt.IsZero() || g.UpdatedAt.IsZero() {
				t.Fatalf("timestamps missing: %+v", g)
			}
		}
		if len(page) < 2 {
			break
		}
		after = gaps.GapCursor(page[len(page)-1])
	}
	if len(seen) != 3 || seen[0] != filed[2] || seen[2] != filed[0] {
		t.Fatalf("alice paged %v, filed %v", seen, filed)
	}
	all, err := svc.ListPage(ctx, ws, experience.Cursor{}, 0)
	if err != nil || len(all) != 4 {
		t.Fatalf("workspace page: %d %v", len(all), err)
	}
	if _, err := svc.ListPage(ctx, ws, experience.Cursor{At: all[0].CreatedAt, ID: "x"}, 10); !errors.Is(err, gaps.ErrInvalidCursor) {
		t.Fatalf("a malformed cursor: %v", err)
	}
}

// A status read adds what rows already record: timestamps, the reason code of
// a terminal transition, the proposal's pull request and the verifying release.
func TestStatusCarriesProgressDetails(t *testing.T) {
	admin, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	alice := auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"}
	closed, err := svc.ReportAs(ctx, reportIn(ws, "closed"), "", alice)
	if err != nil {
		t.Fatal(err)
	}
	prose, err := svc.ReportAs(ctx, reportIn(ws, "prose"), "", alice)
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := svc.ReportAs(ctx, reportIn(ws, "fixed"), "", alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ id, to, reason string }{
		{closed.ID, domain.StateTriaged, "normalize"},
		{closed.ID, domain.StateInsufficientEvidence, "invalid-procedure-skill: the step names an unknown tool"},
		{prose.ID, domain.StateTriaged, "normalize"},
		{prose.ID, domain.StateInsufficientEvidence, "Customer text that must not be returned"},
	} {
		if _, err := svc.Transition(ctx, ws, step.id, step.to, "curator", step.reason); err != nil {
			t.Fatal(err)
		}
	}
	release := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		// The proposal of the gap's investigation attempt names the pull
		// request, even when a newer proposal also lists the gap.
		linked := uuid.NewString()
		if _, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,git_pr_number,git_pr_url,created_at)
			VALUES($1,$2,ARRAY[$3::uuid],'low','merged','update',42,'https://forge.example/pr/42',now()-interval '1 hour')`, linked, ws, fixed.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,git_pr_number,git_pr_url)
			VALUES($1,$2,ARRAY[$3::uuid],'low','open','update',77,'https://forge.example/pr/77')`, uuid.NewString(), ws, fixed.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,policy_version,state,proposal_id)
			VALUES($1,$2,$3,'v1','completed',$4)`, ws, uuid.NewString(), fixed.ID, linked); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
			tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
			VALUES($1,$2,0,'',0,'abc1234','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, release); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
			VALUES($1,$2,'fixture/knowledge','abc1234','tree','policy','dataset',$2)`, ws, release); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE gap_reports SET state='verified' WHERE id=$1`, fixed.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO gap_release_effects(workspace_id,gap_id,release_id,proof_kind,effect) VALUES($1,$2,$3,'retrieval','effective')`,
			ws, fixed.ID, release)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.StatusForAgent(ctx, ws, closed.ID, "actor:alice")
	if err != nil || got.ReasonCode != "invalid-procedure-skill" || got.CreatedAt.IsZero() || got.PullRequest != nil || got.Release != nil {
		t.Fatalf("closed gap: %+v %v", got, err)
	}
	if got, err := svc.StatusForAgent(ctx, ws, prose.ID, "actor:alice"); err != nil || got.ReasonCode != "" {
		t.Fatalf("a prose reason was returned: %+v %v", got, err)
	}
	got, err = svc.Status(ctx, ws, fixed.ID)
	if err != nil || got.PullRequest == nil || got.PullRequest.Number != 42 || got.PullRequest.State != "merged" ||
		got.PullRequest.URL != "https://forge.example/pr/42" || got.Release == nil || got.Release.ID != release || got.Release.SHA != "abc1234" {
		t.Fatalf("verified gap: %+v %v", got, err)
	}
	// An agent gets the number and state, never the URL.
	mine, err := svc.StatusForAgent(ctx, ws, fixed.ID, "actor:alice")
	if err != nil || mine.PullRequest == nil || mine.PullRequest.Number != 42 || mine.PullRequest.State != "merged" || mine.PullRequest.URL != "" {
		t.Fatalf("agent view of the pull request: %+v %v", mine.PullRequest, err)
	}
	// Ownership is unchanged: another actor reads none of it.
	if _, err := svc.StatusForAgent(ctx, ws, fixed.ID, "actor:bob"); !errors.Is(err, gaps.ErrNotFound) {
		t.Fatalf("bob read alice's gap: %v", err)
	}
}
