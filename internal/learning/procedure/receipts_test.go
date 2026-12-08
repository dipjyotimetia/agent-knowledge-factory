package procedure_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/google/uuid"
)

// proposalFor stores a proposal for a gap as the investigation does.
func proposalFor(t *testing.T, r *rig, gapID, decision, approval string) string {
	t.Helper()
	id := uuid.NewString()
	r.exec(t, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,target_paths,source_revisions)
		VALUES($1,$2,ARRAY[$3]::uuid[],'medium',$4,$5,ARRAY['skills/x/SKILL.md'],'[{"location":"l","revision":"r","digest":"sha256:ab"}]'::jsonb)`,
		id, r.ws, gapID, approval, decision)
	return id
}

func setApproval(t *testing.T, r *rig, id, approval string) {
	t.Helper()
	r.exec(t, `UPDATE proposals SET approval_status=$2, updated_at=now() WHERE id=$1`, id, approval)
}

func receipt(t *testing.T, r *rig) *procedure.Receipt {
	t.Helper()
	d, err := r.store.Detail(context.Background(), r.list(t)[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return d.Receipt
}

// 30-E: the receipt follows the proposal. A candidate stays private until a
// human merges. A rejection produces a rejected receipt, no merge and no
// published skill. Effectiveness stays unmeasured and a merged pattern that
// fails again is counted as a recurrence.
func Test30EReceiptFollowsTheProposalFromProposalToMerge(t *testing.T) {
	r := newRig(t)
	r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
	r.drain(t)
	r.dispatch(t)
	gapID := r.starter.calls()[0]
	ctx := context.Background()
	now := r.discClock.now()
	res, err := r.store.SyncReceipts(ctx, now)
	if err != nil || res.Created != 1 {
		t.Fatalf("sync = %+v %v", res, err)
	}
	if rc := receipt(t, r); rc.Status != procedure.ReceiptPending || rc.SupportRuns != 3 || rc.Effectiveness != "unmeasured" || rc.GapID != gapID {
		t.Fatalf("pending receipt = %+v", rc)
	}
	prop := proposalFor(t, r, gapID, "create-skill", "open")
	if res, err = r.store.SyncReceipts(ctx, now); err != nil || res.Updated != 1 {
		t.Fatalf("sync = %+v %v", res, err)
	}
	if rc := receipt(t, r); rc.Status != procedure.ReceiptProposed || rc.Decision != "create-skill" || rc.ProposalID != prop || len(rc.TargetPaths) != 1 {
		t.Fatalf("proposed receipt = %+v", rc)
	}
	// Nothing is published by a proposal.
	if n := r.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND item_type='skill'`, r.ws); n != 0 {
		t.Fatalf("a skill is published before a human merged: %d", n)
	}
	// Syncing again changes nothing, and writes nothing to the audit trail.
	audits := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1`, r.ws)
	if res, err = r.store.SyncReceipts(ctx, now); err != nil || res.Created != 0 || res.Updated != 0 {
		t.Fatalf("repeat sync = %+v %v", res, err)
	}
	if got := r.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1`, r.ws); got != audits {
		t.Fatalf("repeat sync wrote audit events: %d -> %d", audits, got)
	}
	setApproval(t, r, prop, "merged")
	if _, err = r.store.SyncReceipts(ctx, now); err != nil {
		t.Fatal(err)
	}
	if rc := receipt(t, r); rc.Status != procedure.ReceiptMerged || rc.Effectiveness != "unmeasured" || rc.Recurrences != 0 {
		t.Fatalf("merged receipt = %+v", rc)
	}
	// The same pattern fails its independent check after the merge.
	later := verified("later", "qe-9", 8*60)
	later.Outcome, later.Check = "failure", "failure"
	r.expClock.set(learningtest.Base.Add(9 * time.Hour))
	r.ingest(t, later)
	r.discClock.set(learningtest.Base.Add(10 * time.Hour))
	r.drain(t)
	rc := receipt(t, r)
	if rc.Status != procedure.ReceiptMerged || rc.Recurrences != 1 || rc.LastRecurrence == nil || rc.Effectiveness != "unmeasured" {
		t.Fatalf("recurrence = %+v", rc)
	}
	// A later change of the proposal does not rewrite a merge.
	setApproval(t, r, prop, "changes-requested")
	if _, err = r.store.SyncReceipts(ctx, r.discClock.now()); err != nil {
		t.Fatal(err)
	}
	if rc = receipt(t, r); rc.Status != procedure.ReceiptMerged {
		t.Fatalf("a merge was rewritten: %+v", rc)
	}
}

// 30-E: a reviewer rejection or an abstention ends in a receipt that says so.
// Nothing is merged or published.
func Test30EReviewerRejectionAndAbstentionProduceNoSkill(t *testing.T) {
	for name, tc := range map[string]struct {
		decision, approval, want string
	}{
		"rejected":   {"create-skill", "rejected", procedure.ReceiptRejected},
		"abstained":  {"insufficient-evidence", "draft", procedure.ReceiptAbstained},
		"escalation": {"escalate", "draft", procedure.ReceiptAbstained},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.ingest(t, three("qe-1", "qe-2", "qe-3")...)
			r.drain(t)
			r.dispatch(t)
			proposalFor(t, r, r.starter.calls()[0], tc.decision, tc.approval)
			if _, err := r.store.SyncReceipts(context.Background(), r.discClock.now()); err != nil {
				t.Fatal(err)
			}
			if rc := receipt(t, r); rc.Status != tc.want {
				t.Fatalf("receipt = %+v", rc)
			}
			if n := r.count(t, `SELECT count(*) FROM proposals WHERE workspace_id=$1 AND approval_status='merged'`, r.ws); n != 0 {
				t.Fatal("a proposal was merged")
			}
			if n := r.count(t, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND item_type='skill'`, r.ws); n != 0 {
				t.Fatal("a skill was published")
			}
		})
	}
}

// 30-C: when the approved release already holds a skill for the task, the
// candidate records it and the gap points the curator at it. Only the approved
// skills of the active release are considered.
func Test30CEligibleCandidateRecordsOverlappingApprovedSkills(t *testing.T) {
	r := newRig(t)
	body, err := os.ReadFile("../../../examples/banking/fixture-knowledge/skills/movement-event-dedupe/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	const sha = "abc1234567890"
	insert := func(uri, title string, approved bool, rev string) {
		r.exec(t, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,description,body,git_sha,path,status,trust_tier,approved)
			VALUES($1,$2,$3,'skill',$4,'d',$5,$6,'skills/x/SKILL.md','stable','unverified',$7)`, uuid.NewString(), r.ws, uri, title, string(body), rev, approved)
	}
	insert("kb://banking/skills/movement-event-dedupe", "movement-event-dedupe", true, sha)
	// A skill of a staged revision and an unapproved one are never considered.
	insert("kb://banking/skills/staged-event-dedupe", "movement-event-dedupe-staged", true, "fff1234567890")
	insert("kb://banking/skills/draft-event-dedupe", "movement-event-dedupe-draft", false, sha)
	// A skill an operator withdrew is never considered: its text would reach
	// the curator (ADR 0023).
	insert("kb://banking/skills/withdrawn-event-dedupe", "movement-event-dedupe-withdrawn", true, sha)
	r.exec(t, `INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,withdrawn_by,generation_after)
		VALUES($1,$2,'kb://banking/skills/withdrawn-event-dedupe','superseded','operator',1)`, r.ws, uuid.NewString())
	publishFixtureRelease(t, r, sha)
	mk := func(id string, minute int) learningtest.Run {
		run := verified(id, "qe-"+id, minute)
		run.Task = "movement-event-dedupe"
		return run
	}
	r.ingest(t, mk("a", 10), mk("b", 20), mk("c", 30))
	r.drain(t)
	d, err := r.store.Detail(context.Background(), r.list(t)[0].ID)
	if err != nil || len(d.ExistingSkillRefs) != 1 || d.ExistingSkillRefs[0] != "kb://banking/skills/movement-event-dedupe" {
		t.Fatalf("existing refs = %+v %v", d.ExistingSkillRefs, err)
	}
	r.dispatch(t)
	gap, err := r.gaps.Status(context.Background(), r.ws, r.starter.calls()[0])
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ref := range gap.Report.KnowledgeRefs {
		found = found || ref == "kb://banking/skills/movement-event-dedupe"
	}
	if !found || len(gap.Report.KnowledgeRefs) != 2 {
		t.Fatalf("gap refs = %v", gap.Report.KnowledgeRefs)
	}
}

// publishFixtureRelease records sha as the active release, as a promotion
// does, so the published read scope accepts it.
func publishFixtureRelease(t *testing.T, r *rig, sha string) {
	t.Helper()
	id := uuid.NewString()
	r.exec(t, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
		tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
		VALUES($1,$2,0,'',0,$3,'tree','policy','dataset','evaluator','passed','fixture','[]')`, r.ws, id, sha)
	r.exec(t, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
		VALUES($1,$2,'fixture/knowledge',$3,'tree','policy','dataset',$2)`, r.ws, id, sha)
	r.exec(t, `UPDATE workspaces SET published_sha=$2, active_release_id=$3 WHERE id=$1`, r.ws, sha, id)
}
