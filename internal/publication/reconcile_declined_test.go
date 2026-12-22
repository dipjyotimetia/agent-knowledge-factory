package publication

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A reviewer may decline a proposal after the merge matches were listed. The
// capture then neither links the merge nor overwrites the rejection.
func TestReconcileMatchLeavesADeclinedProposal(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	release := f.baseline(t).ReleaseID
	id := uuid.NewString()
	f.tamper(t, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($2,$1,ARRAY[]::uuid[],'low','rejected','update')`, id)
	match := mergeMatch{item: mapping{id: id, number: 7, branch: "akf/x"}, pr: publish.PullRequest{Result: publish.Result{Number: 7, HeadSHA: "h"}, MergeSHA: "m"}}
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return f.svc.reconcileMatch(ctx, tx, release, "head", match, [2]evaluations.Report{}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2`, id); n != 0 {
		t.Fatal("a declined proposal was linked to a merge")
	}
	if n := f.count(t, `SELECT count(*) FROM proposals WHERE workspace_id=$1 AND id=$2 AND approval_status='rejected'`, id); n != 1 {
		t.Fatal("the rejection was overwritten as merged")
	}
}

// A gap left published because its merged fix proved nothing at its own
// promotion is checked again at a later promotion. A release whose comparison
// moves the gap's case verifies it; a gap whose fix the served head no longer
// contains is left alone.
func TestLaterPromotionReverifiesAPublishedGap(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	later := f.publish(t, blueAlpha)
	gap := func(merge string) string {
		t.Helper()
		id, proposal := uuid.NewString(), uuid.NewString()
		f.tamper(t, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($2::uuid,$1,'fixture','test','stale-instruction','s','o','e',$2::text,'published',$2::text,$2::text)`, id)
		f.tamper(t, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id,created_at) VALUES ($1,$2::uuid,'t1','2000-01-01')`, id)
		f.tamper(t, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($2,$1,ARRAY[$3::uuid],'low','merged','update')`, proposal, id)
		f.tamper(t, `INSERT INTO proposal_merge_links(workspace_id,proposal_id,pr_number,merge_sha,release_id,head_sha) VALUES($1,$2,1,$3,$4::uuid,$3)`,
			proposal, merge, f.base.ReleaseID)
		return id
	}
	served, gone := gap(f.base.SHA), gap(strings.Repeat("c", 40))
	raw, err := json.Marshal(retrievalMoved)
	if err != nil {
		t.Fatal(err)
	}
	f.tamper(t, `UPDATE publication_receipts r SET results=$2 FROM workspaces w WHERE w.id=$1 AND r.workspace_id=w.id AND r.candidate_id=w.active_publication_receipt_id`, string(raw))
	if err := f.svc.reconcile(ctx, later.ReleaseID, later.Generation, later.SHA, f.forge.Files(), nil); err != nil {
		t.Fatal(err)
	}
	state := func(id string) string {
		var s string
		if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state FROM gap_reports WHERE workspace_id=$1 AND id=$2::uuid`, f.svc.Workspace, id).Scan(&s)
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := state(served); got != domain.StateVerified {
		t.Fatalf("served fix: %s", got)
	}
	if got := state(gone); got != domain.StatePublished {
		t.Fatalf("a fix the head does not contain: %s", got)
	}
	if n := f.count(t, `SELECT count(*) FROM gap_release_effects WHERE workspace_id=$1 AND gap_id=$2::uuid AND release_id=$3::uuid`, served, later.ReleaseID); n != 1 {
		t.Fatalf("effects %d", n)
	}
}
