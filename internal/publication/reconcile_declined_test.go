package publication

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A reviewer may decline a proposal after the merge matches were listed. The
// capture then neither links the merge nor overwrites the rejection.
func TestReconcileMatchLeavesADeclinedProposal(t *testing.T) {
	f := newControlFixture(t)
	ctx := context.Background()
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
