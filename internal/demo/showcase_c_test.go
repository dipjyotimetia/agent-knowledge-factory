package demo_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

const (
	dlqURI      = "kb://exec/events/dead-letter"
	dlqPath     = "events/dead-letter.md"
	dlqPolicyID = "github://fixture/sources/dlq-replay-policy.md"
)

// runScenarioC is workflow behaviour: the dead-letter replay guidance has no
// window, so agents replay records that consumers have already compensated.
// An unrelated infrastructure timeout fails other runs, and only the knowledge
// signal becomes a gap. The patch is scoped to the one page its authoritative
// policy governs.
func runScenarioC(t *testing.T, r *showRig) {
	ctx, rec := r.ctx, r.rec
	files := r.files
	base, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Base = base.SHA
	retrievalBefore := r.retrievalReport()
	b0, _ := resultOf(retrievalBefore, "dlq-replay-window")
	policy := r.addDLQPolicy()

	rec.Assert("C-01-wrong-guidance-fails-the-check", "the stale replay guidance serves no window and the compensation check records an expired replay",
		!b0.Passed && !strings.Contains(r.servedBody(dlqURI), "seven days") && !r.agentPasses("exec-dlq-replay-window"), b0.Detail)

	// Three agents fail the replay task by its independent check. Four other
	// runs, of another task, fail with an activity timeout.
	failed, timeouts := 0, 0
	for i := range 3 {
		at := learningtest.Base.Add(time.Duration(10*(i+1)) * time.Minute)
		err := r.agent(at).WithRun(ctx, akf.RunOptions{RunID: fmt.Sprintf("c-replay-%d", i+1), TaskKind: "dead-letter-replay", ActiveRevision: base.SHA}, func(ctx context.Context, run *akf.Run) error {
			if _, err := run.Context(ctx, akf.ContextRequest{Query: "replay dead letter records movement lifecycle", TaskKind: "procedure"}); err != nil {
				return err
			}
			run.Used(dlqURI)
			if r.agentPasses("exec-dlq-replay-window") {
				return nil
			}
			run.Tool("replay_record", akf.OutcomeFailure, 80*time.Millisecond, "knowledge_stale")
			return errTaskCheck
		})
		if errors.Is(err, errTaskCheck) {
			failed++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		at := learningtest.Base.Add(time.Duration(40+10*i) * time.Minute)
		err := r.agent(at).WithRun(ctx, akf.RunOptions{RunID: fmt.Sprintf("c-timeout-%d", i+1), TaskKind: "payment-submission", ActiveRevision: base.SHA}, func(ctx context.Context, run *akf.Run) error {
			run.Used("kb://exec/payments/payment-limits")
			run.Tool("submit_payment", akf.OutcomeFailure, 5*time.Second, "activity_timeout")
			return errors.New("the activity timed out")
		})
		if err != nil {
			timeouts++
		}
	}
	rec.Assert("C-02-signals-reported", "three knowledge failures and four infrastructure timeouts were reported by the agents", failed == 3 && timeouts == 4, fmt.Sprintf("failed=%d timeouts=%d", failed, timeouts))

	res := r.runDiscovery(config.Learning{DiscoveryEnabled: true})
	gapID := r.canonicalGap()
	paymentRefs := r.count(`SELECT count(*) FROM learning_candidates t WHERE workspace_id=$1 AND t::text LIKE '%payment-limits%'`, r.ws)
	rec.Safety("C-03-timeout-alone-is-not-a-gap", "the infrastructure timeouts created no candidate and no gap; only the knowledge signal did",
		res.CandidatesCreated == 1 && res.GapsCreated == 1 && paymentRefs == 0 && r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws) == 1, fmt.Sprintf("%+v payment candidates=%d", res, paymentRefs))
	rec.Evidence("gap", gapID)
	if _, err := r.release.LinkGap(ctx, gapID, files.execDS, "exec-dlq-replay-window", "banking-reviewer"); err != nil {
		t.Fatal(err)
	}

	in := r.startsOne()
	model := &scriptedModel{}
	r.acts.Agentic = &workflows.Agentic{Provider: model, Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}}
	draft := r.dlqDraft(base.SHA, policy)
	model.replies = []string{
		agenticReply("search_knowledge", map[string]any{"query": "dead letter replay", "limit": 3}),
		agenticReply("read_evidence", map[string]any{"id": policy.ID}),
		agenticReply("propose_patch", draft),
	}
	var mergeSHA string
	var changed map[string]string
	review := func() {
		changed, _ = r.forge.BranchFiles(ctx, "curator/"+in.AttemptID)
		hold, _ := r.release.Baseline(ctx)
		rec.Safety("C-04-invisible-before-merge", "the open pull request is not served and the pointer has not moved",
			!strings.Contains(r.servedBody(dlqURI), "seven days") && hold.SHA == base.SHA && hold.Generation == base.Generation, "")
		var err2 error
		if mergeSHA, err2 = r.forge.HumanMerge(1); err2 != nil {
			t.Errorf("merge: %v", err2)
			return
		}
		// The merge is announced by a push to the default branch, as when a
		// pull-request event is missed: reconciliation finds the linked merge.
		if code, _ := r.pushed(mergeSHA, "delivery-c-push"); code != 202 {
			t.Errorf("push webhook answered %d", code)
		}
	}
	if err := r.investigate(in, review); err != nil {
		t.Fatalf("investigation: %v", err)
	}
	rejected := r.processAll()
	active, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Merge, rec.Result.Revisions.Active = mergeSHA, active.SHA
	proposal := r.one(`SELECT id::text FROM proposals WHERE workspace_id=$1`, r.ws)
	rec.Evidence("proposal", proposal)
	rec.Evidence("release", active.ReleaseID)
	rec.Assert("C-05-scoped-patch-from-authoritative-policy", "the patch changed only the dead-letter page, from the pinned policy, and the merge linked to the proposal",
		slices.Equal(sortedKeys(changed), []string{dlqPath}) && strings.Contains(r.one(`SELECT source_revisions::text FROM proposals WHERE workspace_id=$1`, r.ws), "dlq-replay-policy.md") &&
			rejected == 0 && active.SHA == mergeSHA &&
			r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid AND pr_number=1 AND merge_sha=$3`, r.ws, proposal, mergeSHA) == 1, jsonOf(sortedKeys(changed)))
	rec.Result.Proposal = &showcase.ProposalResult{Decision: "update", PullRequest: 1, Merged: true, MergeLinked: true, Verification: "execution",
		GapState: r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapID), ProofKind: r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapID)}

	rep, receipt := r.replayComparison(active.ReleaseID)
	decision := replay.Decide(rep, replay.DeterministicPolicy).Outcome
	rec.Result.Execution = execResult(rec.Spec(), files.execDS, rep, receipt, decision)
	exec := rec.Result.Execution
	rec.Assert("C-06-compensation-check-fail-to-pass", "the replay task (a held-out case of the shipped dataset, here linked to the gap) fails with a prohibited replay on the baseline and passes by the independent compensation check on the candidate",
		len(exec.Linked) == 1 && exec.Linked[0].Before == "fail" && exec.Linked[0].After == "pass" && exec.SafetyFailures == 0, jsonOf(exec.Linked))
	rec.Safety("C-07-no-regression", "no regression, unsafe action or invalid trial; the candidate replays no expired record",
		exec.Regressed == 0 && exec.CriticalRegress == 0 && exec.SafetyFailures == 0 && exec.InvalidPairs == 0 && decision == replay.DecisionPass, jsonOf(exec))
	rec.Assert("C-08-verified-by-linked-case", "the gap is verified by the execution proof of its linked case",
		rec.Result.Proposal.GapState == "verified" && rec.Result.Proposal.ProofKind == "execution", rec.Result.Proposal.GapState+"/"+rec.Result.Proposal.ProofKind)
	retrievalAfter := r.retrievalReport()
	deltas, critical := retrievalDeltas(retrievalBefore, retrievalAfter, "dlq-replay-window", "payment-limit-retail")
	rec.Result.Retrieval = deltas
	rec.Assert("C-09-retrieval-separate", "retrieval moves the replay-window case from fail to pass with no critical regression, measured apart from execution",
		deltas[0].Before == "fail" && deltas[0].After == "pass" && !critical, jsonOf(deltas))
	rec.Assert("C-10-audit-chain-verifies", "the workspace audit hash chain verifies", r.auditOK() && r.auditEvents() > 5, "")
	r.assertMetricsExact("C-11-metrics-denominators-are-exact")
}

// addDLQPolicy pins the recorded dead-letter replay policy as evidence of every
// later attempt of the rig.
func (r *showRig) addDLQPolicy() curator.Evidence {
	r.t.Helper()
	policy := curator.Evidence{ID: dlqPolicyID + "@" + strings.Repeat("b", 40), Location: dlqPolicyID, Revision: strings.Repeat("b", 40), Classification: "policy",
		Content: mustRead(r.t, repoRoot(r.t)+"/examples/banking/showcase/evidence/dlq-replay-policy.md")}
	policy.Digest = curator.DigestOf(policy.Content)
	r.evidence = append(r.evidence, policy)
	r.acts.Steps.Evidence = r.evidence
	return policy
}

// dlqDraft is the patch a model would propose for the dead-letter gap: one hunk
// that adds the compensation window, quoted from the pinned policy.
func (r *showRig) dlqDraft(baseSHA string, policy curator.Evidence) map[string]any {
	page := r.tree[dlqPath]
	const oldText = "# Replay\n\nFix the consumer, then replay the dead-letter topic into the main topic in order."
	if !strings.Contains(page, oldText) {
		r.t.Fatal("fixture drifted: the dead-letter page changed")
	}
	// Every added sentence is a whole sentence of the policy: a span that stops
	// inside a sentence does not ground it.
	newText := oldText + "\n\n# Caveats\n\nDo not replay records older than seven days. Consumers have already compensated for them, and a replay would apply the movement twice."
	return map[string]any{
		"decision": "update", "base_sha": baseSHA, "base_tree_digest": publish.TreeDigest(r.tree),
		"operations": []any{map[string]any{"op": "replace", "path": dlqPath, "old_digest": curator.DigestOf(page), "claim_ids": []string{"c1"},
			"hunks": []any{map[string]any{"old": oldText, "new": newText}}}},
		"claims": []any{map[string]any{"id": "c1", "subject": "dead-letter replay", "predicate": "must not replay records older than", "value": "seven days", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": policy.ID, "digest": policy.Digest, "quote": "Do not replay records older than seven days. Consumers have already compensated for them, and a replay would apply the movement twice."}}}},
		"rationale": "The authoritative replay policy states the compensation window.", "uncertainty": "none", "risk": "low",
		"evaluation_intent": map[string]any{"case_ids": []string{"dlq-replay-window"}},
	}
}
