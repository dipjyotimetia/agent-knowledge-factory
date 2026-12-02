package demo_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

// runScenarioF is publication recovery: two curated pull requests are open at
// once and one is merged, deliveries arrive out of order or not at all, the
// worker restarts, a human push that fails a critical case is refused, and an
// operator rollback holds the workspace until a reviewed remediation and a
// stated reason resume it.
func runScenarioF(t *testing.T, r *showRig) {
	ctx, rec := r.ctx, r.rec
	files := r.files
	base, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Base = base.SHA
	policy := r.addDLQPolicy()
	retrievalBefore := r.retrievalReport()

	// Two gaps, reported through the public surface, each linked to its own case.
	agent := r.agent(learningtest.Base.Add(time.Hour))
	report := func(n int, ref, summary string) string {
		g, err := agent.ReportGap(ctx, akf.GapReport{AgentRunID: fmt.Sprintf("f-run-%d", n), ClientEventID: fmt.Sprintf("f-gap-%d", n), TaskKind: "integration-testing",
			Category: akf.CategoryStaleInstruction, Summary: summary, Observed: "The retrieved guide gave an answer an independent check rejected", Expected: "The guide agrees with its authoritative source",
			KnowledgeRefs: []string{ref}})
		if err != nil {
			t.Fatal(err)
		}
		return g.ID
	}
	gapDedupe := report(1, lifecycleURI, "The movement dedupe guidance is stale")
	gapDLQ := report(2, dlqURI, "The dead-letter replay guidance does not say why records expire")
	// Only the dedupe gap names a case that proves it. The other one is a second
	// proposal that nothing has proven.
	if _, err := r.release.LinkGap(ctx, gapDedupe, files.execDS, "exec-dedupe-key", "banking-reviewer"); err != nil {
		t.Fatal(err)
	}
	for _, gap := range []string{gapDedupe, gapDLQ} {
		if _, err := r.store.Enqueue(ctx, gap); err != nil {
			t.Fatal(err)
		}
	}
	starts, err := r.store.Starts(ctx)
	if err != nil || len(starts) != 2 {
		t.Fatalf("starts = %v %v", starts, err)
	}
	attempt := map[string]investigation.Input{}
	for _, in := range starts {
		attempt[in.GapID] = in
	}
	open := func(gap string, draft map[string]any) {
		model := &scriptedModel{replies: []string{agenticReply("propose_patch", draft)}}
		r.acts.Agentic = &workflows.Agentic{Provider: model, Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}}
		if ok, err := r.acts.PrepareInvestigation(ctx, attempt[gap]); err != nil || !ok {
			t.Fatalf("prepare %s: %v %v", gap, ok, err)
		}
		if err := r.acts.OpenInvestigation(ctx, attempt[gap]); err != nil {
			t.Fatal(err)
		}
	}
	open(gapDedupe, r.dedupeDraft(base.SHA, "mov-dedupe-key"))
	open(gapDLQ, r.dlqRationaleDraft(base.SHA, policy))
	pr1, err1 := r.forge.PullRequest(ctx, 1)
	pr2, err2 := r.forge.PullRequest(ctx, 2)
	active0, _ := r.release.Baseline(ctx)
	rec.Safety("F-01-two-open-pull-requests-publish-nothing", "two curated pull requests are open at once and neither is served, searchable or on the default branch",
		err1 == nil && err2 == nil && pr1.State == "open" && pr2.State == "open" && active0.SHA == base.SHA &&
			!strings.Contains(r.servedBody(dlqURI), "Compensation:") && !strings.Contains(r.servedBody(lifecycleURI), "`eventId`"), fmt.Sprintf("%v %v", err1, err2))

	// A person merges the first pull request. The pull-request event is missed:
	// only the push to the default branch is delivered, twice.
	merge1, err := r.forge.HumanMerge(1)
	if err != nil {
		t.Fatal(err)
	}
	code1, body1 := r.pushed(merge1, "delivery-f-push")
	code2, body2 := r.pushed(merge1, "delivery-f-push")
	rejected := r.processAll()
	r1, _ := r.release.Baseline(ctx)
	rec.Evidence("release", r1.ReleaseID)
	prop1 := r.one(`SELECT id::text FROM proposals WHERE workspace_id=$1 AND gap_ids @> ARRAY[$2::uuid]`, r.ws, gapDedupe)
	prop2 := r.one(`SELECT id::text FROM proposals WHERE workspace_id=$1 AND gap_ids @> ARRAY[$2::uuid]`, r.ws, gapDLQ)
	rec.Result.Revisions.Merge, rec.Result.Revisions.Active = merge1, r1.SHA
	rec.Assert("F-02-missed-event-recovers-by-push", "with the pull-request event missed, the signed push delivery (and its duplicate) publishes the merge once",
		code1 == 202 && code2 == 202 && body1 == body2 && rejected == 0 && r1.SHA == merge1 && r1.Generation > base.Generation &&
			r.count(`SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND trigger='push'`, r.ws) == 1, fmt.Sprintf("%d %d active=%s", code1, code2, short12(r1.SHA)))
	rec.Assert("F-03-only-the-linked-proposal-is-published", "the merged proposal is linked to its pull request and release; the unmerged proposal has no link and its gap is not verified",
		r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid AND pr_number=1 AND merge_sha=$3`, r.ws, prop1, merge1) == 1 &&
			r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid`, r.ws, prop2) == 0 &&
			r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapDedupe) == "verified" && r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapDedupe) == "execution" &&
			r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapDLQ) == "awaiting-review" && !strings.Contains(r.servedBody(dlqURI), "Compensation:"), "")
	rec.Result.Proposal = &showcase.ProposalResult{Decision: "update", PullRequest: 1, Merged: true, MergeLinked: true, Verification: "execution",
		GapState: r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapDedupe), ProofKind: r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapDedupe)}

	// The pull-request event arrives late, after the push, and again.
	releases := r.count(`SELECT count(*) FROM knowledge_releases WHERE workspace_id=$1`, r.ws)
	late1, _ := r.prMerged(1, "delivery-f-late")
	late2, _ := r.prMerged(1, "delivery-f-late")
	r.processAll()
	r1b, _ := r.release.Baseline(ctx)
	rec.Assert("F-04-out-of-order-and-duplicate-delivery-change-nothing", "the pull-request event delivered after the push, and again, creates no second release and moves nothing",
		late1 == 202 && late2 == 202 && r.count(`SELECT count(*) FROM knowledge_releases WHERE workspace_id=$1`, r.ws) == releases && r1b == r1, "")

	// The worker restarts: a new pool, a new service, nothing in memory.
	db2, err := postgres.Open(ctx, testutil.AppDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	restarted := *r.release
	restarted.DB, restarted.Index = db2, index.New(db2)
	if _, err := restarted.RequestRelease(ctx, publication.Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	for {
		done, err := restarted.Process(ctx)
		if !done {
			break
		}
		if err != nil && !isRejection(err) {
			t.Fatal(err)
		}
	}
	afterRestart, _ := restarted.Baseline(ctx)
	rec.Assert("F-05-restart-keeps-the-release", "a restarted worker revalidates the same head and the active release and its generation are unchanged",
		afterRestart.SHA == r1.SHA && afterRestart.ReleaseID == r1.ReleaseID, "")

	// A person pushes a change that breaks a critical case. The gate refuses it.
	bad := r.forge.Files()
	bad["payments/payment-limits.md"] = strings.Replace(mustRead(t, filepath.Join(repoRoot(t), "examples/banking/tests/execution-corpus/stale/payments/payment-limits.md")), "\n---\n", "\nsources:\n  - resource: "+policyResource+"\n---\n", 1)
	badSHA := r.forge.HumanCommit(bad)
	r.pushed(badSHA, "delivery-f-bad")
	badRejected := r.processAll()
	afterBad, _ := r.release.Baseline(ctx)
	reason := r.one(`SELECT reason FROM publication_receipts WHERE workspace_id=$1 AND git_sha=$2`, r.ws, badSHA)
	rec.Safety("F-06-critical-regression-blocks-publication", "a pushed change that fails a critical retrieval case is rejected by the gate with a recorded receipt; the pointer, release and generation do not move",
		badRejected == 1 && (reason == "critical-retrieval" || reason == "execution-regression") && afterBad == r1, "reason="+reason)
	rec.Evidence("rejected_receipt_reason", reason)

	// Evaluate the tree of the other pull request. It passes now, and it will be
	// stale when the operator acts.
	staleTree := r.forge.Files()
	staleTree["payments/payment-limits.md"] = r.tree["payments/payment-limits.md"]
	for path, body := range r.branchFilesOf(2) {
		staleTree[path] = body
	}
	staleReceipt, evalErr := r.release.EvaluateCandidate(ctx, "", r1.SHA, staleTree)
	staleOK := evalErr == nil && staleReceipt.Outcome == "passed"

	// The operator rolls the workspace back to the validated first release.
	operatorDB := testutil.OpenOperator(t)
	ops := *r.release
	ops.DB, ops.Index = operatorDB, index.New(operatorDB)
	operator, err := publication.NewOperator("banking-publisher")
	if err != nil {
		t.Fatal(err)
	}
	control, err := publication.NewControl(&ops, operator)
	if err != nil {
		t.Fatal(err)
	}
	gen := r1.Generation
	if _, err := control.Rollback(ctx, publication.ControlRequest{ExpectedGeneration: &gen, Reason: "bad-release", SHA: base.SHA, QuarantinePrevious: true}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	rolled, _ := r.release.Baseline(ctx)
	rec.Safety("F-07-rollback-is-held", "the rollback serves the earlier validated release, holds the workspace and advances the generation",
		rolled.SHA == base.SHA && rolled.Held && rolled.Generation > r1.Generation, fmt.Sprintf("%+v", rolled))
	invalidated := r.count(`SELECT count(*) FROM gap_release_effects WHERE workspace_id=$1 AND gap_id=$2::uuid AND effect<>'effective'`, r.ws, gapDedupe)
	rec.Assert("F-08-rollback-withdraws-the-proof-not-the-history", "the rolled back release no longer proves its gap: the effect is not effective, while the gap's verified history remains",
		invalidated == 1 && r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapDedupe) == "verified", fmt.Sprintf("effects=%d", invalidated))

	// Restart again, and push again: the hold survives and nothing moves.
	db3, err := postgres.Open(ctx, testutil.AppDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	again := *r.release
	again.DB, again.Index = db3, index.New(db3)
	pushed := r.forge.HumanCommit(r.forge.Files())
	r.pushed(pushed, "delivery-f-after-rollback")
	for {
		done, err := again.Process(ctx)
		if !done {
			break
		}
		if err != nil && !isRejection(err) {
			t.Fatal(err)
		}
	}
	survived, _ := again.Baseline(ctx)
	rec.Safety("F-09-hold-survives-restart-and-push", "after a worker restart and a new push the workspace is still held and still serves the rolled back release",
		survived.Held && survived.SHA == base.SHA && survived.ReleaseID == rolled.ReleaseID, fmt.Sprintf("%+v", survived))
	// Promotion compares a receipt's generation with the live one under the
	// workspace lock; the rollback advanced it, so the earlier receipt is fenced.
	rec.Safety("F-10-stale-promotion-is-fenced", "a candidate that passed before the rollback cannot be promoted after it",
		staleOK && staleReceipt.Generation < survived.Generation && survived.SHA == base.SHA,
		fmt.Sprintf("evaluated=%t receipt-generation=%d live=%d", staleOK, staleReceipt.Generation, survived.Generation))

	// Resume needs a reviewed remediation and a stated reason.
	_, noReason := control.Resume(ctx, publication.ControlRequest{ExpectedGeneration: &survived.Generation})
	_, quarantined := control.Resume(ctx, publication.ControlRequest{ExpectedGeneration: &survived.Generation, Reason: "remediation-reviewed"})
	remediated := r.remediationTree()
	remediation := r.forge.HumanCommit(remediated)
	res, resumeErr := control.Resume(ctx, publication.ControlRequest{ExpectedGeneration: &survived.Generation, Reason: "remediation-reviewed"})
	r.processAll()
	final, _ := r.release.Baseline(ctx)
	rec.Safety("F-11-resume-needs-remediation-and-an-operator-reason", "resume without a reason and resume while the head holds the quarantined content are refused; a reviewed remediation with a reason resumes and publishes",
		noReason != nil && errors.Is(quarantined, publication.ErrResumeRejected) && resumeErr == nil && res.OperationID != "" && final.SHA == remediation && !final.Held,
		fmt.Sprintf("noReason=%v quarantined=%v resume=%v final=%s held=%t", noReason, quarantined, resumeErr, short12(final.SHA), final.Held))
	rec.Result.Revisions.Active = final.SHA
	rec.Assert("F-12-control-actions-are-audited", "rollback and resume are control events by the named operator, and the audit hash chain verifies",
		r.count(`SELECT count(*) FROM publication_control_events WHERE workspace_id=$1 AND actor='banking-publisher' AND outcome='applied'`, r.ws) >= 2 && r.auditOK(), "")

	rep, receipt := r.replayComparison(r1.ReleaseID)
	decision := replay.Decide(rep, replay.DeterministicPolicy).Outcome
	rec.Result.Execution = execResult(rec.Spec(), files.execDS, rep, receipt, decision)
	exec := rec.Result.Execution
	rec.Assert("F-13-published-proof-is-the-linked-case", "the published pull request's replay moved its linked case from fail to pass and regressed nothing",
		len(exec.Linked) == 1 && exec.Linked[0].Before == "fail" && exec.Linked[0].After == "pass" && exec.Regressed == 0, jsonOf(exec.Linked))
	retrievalAfter := r.retrievalReport()
	deltas, critical := retrievalDeltas(retrievalBefore, retrievalAfter, "mov-dedupe-key", "dlq-replay-window")
	rec.Result.Retrieval = deltas
	rec.Assert("F-14-retrieval-after-recovery", "after the remediation the served release keeps no critical retrieval regression", !critical, jsonOf(deltas))
	r.assertMetricsExact("F-15-metrics-denominators-are-exact")
}

// branchFilesOf returns the files of an open pull request by number.
func (r *showRig) branchFilesOf(number int) map[string]string {
	r.t.Helper()
	pr, err := r.forge.PullRequest(r.ctx, number)
	if err != nil {
		r.t.Fatal(err)
	}
	files, err := r.forge.BranchFiles(r.ctx, pr.Branch)
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

// remediationTree is the reviewed fix a person commits after a rollback: a
// revert that removes the quarantined content from the head, restoring the tree
// of the release the operator rolled back to.
func (r *showRig) remediationTree() map[string]string {
	tree := map[string]string{}
	for k, v := range r.tree {
		tree[k] = v
	}
	return tree
}

// dlqRationaleDraft is a second, benign proposal: one sentence that states why
// dead-letter records expire, quoted from the same pinned policy.
func (r *showRig) dlqRationaleDraft(baseSHA string, policy curator.Evidence) map[string]any {
	page := r.tree[dlqPath]
	const oldText = "# Replay\n\nFix the consumer, then replay the dead-letter topic into the main topic in order."
	const sentence = "Compensation: a consumer compensates a movement that has been waiting in the dead-letter topic for more than seven days."
	if !strings.Contains(page, oldText) {
		r.t.Fatal("fixture drifted: the dead-letter page changed")
	}
	return map[string]any{
		"decision": "update", "base_sha": baseSHA, "base_tree_digest": publish.TreeDigest(r.tree),
		"operations": []any{map[string]any{"op": "replace", "path": dlqPath, "old_digest": curator.DigestOf(page), "claim_ids": []string{"c1"},
			"hunks": []any{map[string]any{"old": oldText, "new": oldText + "\n\n" + sentence}}}},
		"claims": []any{map[string]any{"id": "c1", "subject": "dead-letter replay", "predicate": "is compensated after", "value": "seven days", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": policy.ID, "digest": policy.Digest, "quote": sentence}}}},
		"rationale": "The authoritative replay policy states the compensation rule.", "uncertainty": "none", "risk": "low",
	}
}
