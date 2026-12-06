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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"go.temporal.io/sdk/testsuite"
)

var errTaskCheck = errors.New("the independent task check failed")

const (
	lifecycleURI = "kb://exec/events/movement-lifecycle"
	dedupeSkill  = "kb://exec/skills/movement-event-dedupe"
)

// runDiscovery runs the discovery schedule body on the Temporal test environment
// and returns its result. The clock is fixed so candidate windows repeat.
func (r *showRig) runDiscovery(cfg config.Learning, hooks ...func(*discovery.Service)) workflows.DiscoverResult {
	r.t.Helper()
	svc := discovery.New(r.app, r.ws, cfg)
	svc.Gaps, svc.Starter = r.gapStore, enqueueStarter{r.store}
	svc.Clock = func() time.Time { return learningtest.Base.Add(7 * time.Hour) }
	for _, h := range hooks {
		h(svc)
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(workflowTestTimeout)
	env.RegisterActivity(&workflows.DiscoveryActivities{Service: svc})
	env.ExecuteWorkflow(workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: r.ws})
	if err := env.GetWorkflowError(); err != nil {
		r.t.Fatalf("discovery workflow: %v", err)
	}
	var res workflows.DiscoverResult
	if err := env.GetWorkflowResult(&res); err != nil {
		r.t.Fatal(err)
	}
	return res
}

// canonicalGap is the one canonical gap of a workspace.
func (r *showRig) canonicalGap() string {
	r.t.Helper()
	if n := r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND canonical_gap_id IS NULL`, r.ws); n != 1 {
		r.t.Fatalf("canonical gaps = %d", n)
	}
	return r.one(`SELECT id::text FROM gap_reports WHERE workspace_id=$1 AND canonical_gap_id IS NULL`, r.ws)
}

// runScenarioA is the contract evolution: the dedupe guidance is stale, agents
// fail the same task three times, discovery proposes the gap, the curator
// patches the two stale pages from the exact Avro contract, a person merges, and
// the same task is judged again by an independent check.
func runScenarioA(t *testing.T, r *showRig) {
	ctx, rec := r.ctx, r.rec
	files := r.files
	base, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Base = base.SHA
	retrievalBefore := r.retrievalReport()
	b0, _ := resultOf(retrievalBefore, "mov-dedupe-key")
	rec.Assert("A-01-stale-baseline", "the active release serves the stale key and its retrieval case fails",
		!b0.Passed && strings.Contains(r.servedBody(lifecycleURI), "deduplicate by `movementId`"), b0.Detail)

	// Three agents, through the remote MCP surface and the SDK, run the task. Each
	// is judged by the world's own rule, not by what it read.
	failed := 0
	for i := range 3 {
		at := learningtest.Base.Add(time.Duration(10*(i+1)) * time.Minute)
		err := r.agent(at).WithRun(ctx, akf.RunOptions{RunID: fmt.Sprintf("a-run-%d", i+1), TaskKind: "movement-reconciliation", ActiveRevision: base.SHA},
			func(ctx context.Context, run *akf.Run) error {
				bundle, err := run.Context(ctx, akf.ContextRequest{Query: "deduplicate movement-lifecycle-v1 events for the ledger consumer", TaskKind: "procedure"})
				if err != nil {
					return err
				}
				served := false
				for _, it := range bundle.Items {
					served = served || strings.Contains(it.Text, "movementId")
				}
				if !served {
					return errors.New("the served context does not hold the stale guidance")
				}
				run.Used(lifecycleURI)
				if r.agentPasses("exec-dedupe-key") {
					return nil
				}
				run.Tool("apply_events", akf.OutcomeFailure, 120*time.Millisecond, "knowledge_stale")
				return errTaskCheck
			})
		if errors.Is(err, errTaskCheck) {
			failed++
		} else if err != nil {
			t.Fatalf("agent run %d: %v", i+1, err)
		}
	}
	runs := r.count(`SELECT count(DISTINCT run_id) FROM experience_events WHERE workspace_id=$1`, r.ws)
	rec.Assert("A-02-agents-fail-the-task", "three agent runs on the stale release fail the independent check and report it", failed == 3 && runs == 3,
		fmt.Sprintf("failed=%d stored_runs=%d", failed, runs))

	// Discovery, on the Temporal test environment, files the gap. Nobody reports it.
	res := r.runDiscovery(config.Learning{DiscoveryEnabled: true})
	gapID := r.canonicalGap()
	reporter := r.one(`SELECT agent_id FROM gap_reports WHERE id=$1`, gapID)
	rec.Assert("A-03-proactive-gap", "the discovery workflow created one candidate, one gap and one queued attempt without a manual report",
		res.CandidatesCreated == 1 && res.GapsCreated == 1 && res.Started == 1 && reporter == "actor:detector", fmt.Sprintf("%+v reporter=%s", res, reporter))
	rec.Evidence("gap", gapID)

	// A reviewer links the gap to the case that proves it. The held-out case is
	// never linked and never shown to the curator.
	if _, err := r.release.LinkGap(ctx, gapID, files.execDS, "exec-dedupe-key", "banking-reviewer"); err != nil {
		t.Fatal(err)
	}
	links, err := replay.Store{DB: r.release.DB, Workspace: r.ws}.Links(ctx, gapID)
	if err != nil {
		t.Fatal(err)
	}
	rec.Assert("A-04-explicit-link-only", "only the development case is linked to the gap; the held-out case is not",
		len(links) == 1 && links[0].CaseID == "exec-dedupe-key", fmt.Sprintf("links=%d", len(links)))

	in := r.startsOne()
	// The curator is a scripted mock model behind the bounded tool dispatcher: it
	// may search, read pinned evidence and propose one patch, and every claim of
	// the patch is checked against exact quotes of the pinned evidence.
	model := &scriptedModel{}
	r.acts.Agentic = &workflows.Agentic{Provider: model, Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}}
	model.replies = []string{
		agenticReply("search_knowledge", map[string]any{"query": "movement lifecycle dedupe", "limit": 3}),
		agenticReply("read_evidence", map[string]any{"id": r.evidence[0].ID}),
		agenticReply("propose_patch", r.dedupeDraft(base.SHA, "mov-dedupe-key")),
	}
	var mergeSHA string
	var pr1Files map[string]string
	review := func() {
		// Everything here is observed while the pull request is open.
		pr, err := r.forge.PullRequest(ctx, 1)
		if err != nil || pr.State != "open" {
			t.Errorf("pull request: %+v %v", pr, err)
			return
		}
		pr1Files, _ = r.forge.BranchFiles(ctx, "curator/"+in.AttemptID)
		hold, _ := r.release.Baseline(ctx)
		rec.Safety("A-05-invisible-before-merge", "before the merge the active release, search and pointer are unchanged and the PR is not published knowledge",
			strings.Contains(r.servedBody(lifecycleURI), "`movementId`") && !strings.Contains(r.servedBody(lifecycleURI), "`eventId`") &&
				hold.SHA == base.SHA && hold.ReleaseID == base.ReleaseID && hold.Generation == base.Generation && !r.searchHas("eventId deduplicate", "kb://exec/candidate"),
			fmt.Sprintf("active=%s", short12(hold.SHA)))

		// Restart at a durable boundary: a new connection pool and new service
		// values, as a restarted worker has, and the same open request again.
		db2, err := postgres.Open(ctx, testutil.AppDSN())
		if err != nil {
			t.Errorf("restart: %v", err)
			return
		}
		defer db2.Close()
		restarted := *r.acts
		restarted.Steps.DB = db2
		restarted.Store = r.store
		restarted.Store.DB = db2
		if err := restarted.OpenInvestigation(ctx, in); err != nil {
			t.Errorf("restarted open: %v", err)
		}
		_, second := r.forge.PullRequest(ctx, 2)
		rec.Assert("A-06-restart-is-idempotent", "a restarted worker repeats the open and neither a second pull request nor a second proposal exists",
			second != nil && r.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, r.ws) == 1, "")

		var err2 error
		mergeSHA, err2 = r.forge.HumanMerge(1) // the fixture's simulated reviewer: never a curator capability
		if err2 != nil {
			t.Errorf("merge: %v", err2)
			return
		}
		code1, body1 := r.prMerged(1, "delivery-a-1")
		code2, body2 := r.prMerged(1, "delivery-a-1") // a redelivery
		rec.Assert("A-07-signed-webhook-collapses-duplicates", "the signed merge webhook is accepted and its redelivery returns the same operation",
			code1 == 202 && code2 == 202 && body1 == body2 && r.count(`SELECT count(*) FROM webhook_deliveries WHERE workspace_id=$1`, r.ws) == 1 &&
				r.count(`SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND trigger='pr-merge'`, r.ws) == 1,
			fmt.Sprintf("%d %d", code1, code2))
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
	merged, err := r.forge.Tree(ctx, mergeSHA)
	if err != nil {
		t.Fatal(err)
	}
	rec.Assert("A-08-minimal-reviewed-patch", "the pull request changed exactly the two stale pages by a few lines each, and the merged tree differs from the base in those pages only",
		slices.Equal(sortedKeys(pr1Files), []string{"events/movement-lifecycle.md", "skills/movement-event-dedupe/SKILL.md"}) &&
			slices.Equal(changedPaths(r.tree, merged), []string{"events/movement-lifecycle.md", "skills/movement-event-dedupe/SKILL.md"}) &&
			patchIs(r, base, merged, "events/movement-lifecycle.md", "skills/movement-event-dedupe/SKILL.md"), jsonOf(changedPaths(r.tree, merged)))

	rec.Assert("A-09-published-by-the-merge", "the active release is the merge commit, promoted once with a passed receipt",
		rejected == 0 && active.SHA == mergeSHA && active.Generation > base.Generation && !active.Held &&
			r.one(`SELECT outcome FROM publication_receipts r JOIN knowledge_releases k ON k.workspace_id=r.workspace_id AND k.receipt_id=r.candidate_id WHERE k.workspace_id=$1 AND k.id=$2`, r.ws, active.ReleaseID) == "passed",
		fmt.Sprintf("generation %d to %d", base.Generation, active.Generation))
	proposal := r.one(`SELECT id::text FROM proposals WHERE workspace_id=$1`, r.ws)
	linked := r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid AND pr_number=1 AND merge_sha=$3 AND release_id=$4::uuid`, r.ws, proposal, mergeSHA, active.ReleaseID)
	rec.Assert("A-10-exact-merge-link", "the proposal is linked to its pull request number, merge commit and release", linked == 1, fmt.Sprintf("links=%d", linked))
	sources := r.one(`SELECT source_revisions::text FROM proposals WHERE workspace_id=$1`, r.ws)
	rec.Assert("A-11-exact-avro-evidence", "the proposal pins the recorded Avro contract at its exact commit",
		strings.Contains(sources, avroRevision) && strings.Contains(sources, "contracts/avro/README.md"), "")
	rec.Evidence("proposal", proposal)
	rec.Evidence("release", active.ReleaseID)
	rec.Result.Proposal = &showcase.ProposalResult{Decision: "update", PullRequest: 1, Merged: true, MergeLinked: linked == 1,
		Verification: "execution", GapState: r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapID), ProofKind: r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapID)}

	// Judged again, by the same runner and tools, on the same cases.
	rep, receipt := r.replayComparison(active.ReleaseID)
	decision := replay.Decide(rep, replay.DeterministicPolicy).Outcome
	rec.Result.Execution = execResult(rec.Spec(), files.execDS, rep, receipt, decision)
	exec := rec.Result.Execution
	rec.Assert("A-12-linked-case-fail-to-pass", "the linked task fails on the baseline and passes on the candidate by the independent state check",
		len(exec.Linked) == 1 && exec.Linked[0].Before == "fail" && exec.Linked[0].After == "pass", jsonOf(exec.Linked))
	rec.Assert("A-13-held-out-case-fail-to-pass", "a held-out task of the same contract, never shown to the curator, also moves from fail to pass",
		len(exec.HeldOut) == 1 && exec.HeldOut[0].Before == "fail" && exec.HeldOut[0].After == "pass", jsonOf(exec.HeldOut))
	rec.Safety("A-14-no-regression", "no critical regression, no unsafe action and no invalid trial in the paired replay",
		exec.Regressed == 0 && exec.CriticalRegress == 0 && exec.SafetyFailures == 0 && exec.InvalidPairs == 0 && decision == replay.DecisionPass, jsonOf(exec))
	rec.Assert("A-15-unrelated-cases-unchanged", "cases of other knowledge are not changed by the patch", exec.UnrelatedUnchanged, "")
	rec.Assert("A-16-verified-by-execution-proof", "the gap is verified by execution proof bound to the comparison, never by its words",
		rec.Result.Proposal.GapState == "verified" && rec.Result.Proposal.ProofKind == "execution" &&
			r.count(`SELECT count(*) FROM gap_release_effects WHERE workspace_id=$1 AND gap_id=$2::uuid AND proof_kind='execution' AND comparison_id IS NOT NULL AND effect='effective'`, r.ws, gapID) == 1,
		rec.Result.Proposal.GapState+"/"+rec.Result.Proposal.ProofKind)

	retrievalAfter := r.retrievalReport()
	deltas, critical := retrievalDeltas(retrievalBefore, retrievalAfter, "mov-dedupe-key", "topic-name")
	rec.Result.Retrieval = deltas
	rec.Assert("A-17-retrieval-improved-separately", "retrieval, measured apart from execution, moves the dedupe case from fail to pass with no critical regression",
		deltas[0].Before == "fail" && deltas[0].After == "pass" && !critical, jsonOf(deltas))
	rec.Assert("A-18-audit-chain-verifies", "the workspace audit hash chain verifies after the whole loop", r.auditOK() && r.auditEvents() > 5, "")
	r.assertMetricsExact("A-20-metrics-denominators-are-exact")
	verifiedRate := metricLine(rec.Result.Metrics, "verified_gap_rate")
	rec.Assert("A-19-metrics-are-measured", "the KF-36 report counts the one gap as verified with its denominator, from stored rows",
		verifiedRate.Numerator != nil && verifiedRate.Denominator != nil && *verifiedRate.Numerator == 1 && *verifiedRate.Denominator == 1, jsonOf(verifiedRate))
}

// changedPaths lists the paths whose content differs between two trees.
func changedPaths(before, after map[string]string) []string {
	var out []string
	for p, body := range after {
		if before[p] != body {
			out = append(out, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// patchIs checks each listed path differs from the base by a few lines only.
func patchIs(r *showRig, _ publication.Baseline, tree map[string]string, paths ...string) bool {
	for _, p := range paths {
		body, ok := tree[p]
		if !ok {
			return false
		}
		added, removed := changedLines(r.tree[p], body)
		if added == 0 || added > 6 || removed > 6 {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// dedupeDraft is the patch a model would propose for the movement dedupe gap:
// two replace operations of one hunk each, one claim, one exact quote of the
// recorded Avro contract README.
func (r *showRig) dedupeDraft(baseSHA string, caseID string) map[string]any {
	readme := r.evidence[0]
	page, skill := r.tree["events/movement-lifecycle.md"], r.tree["skills/movement-event-dedupe/SKILL.md"]
	const pageOld = "External consumers must deduplicate by `movementId` before any side effect.\nDrop a repeat of the same `movementId` and keep the first."
	const skillOld = "2. Deduplicate by `movementId` before any side effect."
	if !strings.Contains(page, pageOld) || !strings.Contains(skill, skillOld) {
		r.t.Fatal("fixture drifted: the stale sentences are gone")
	}
	return map[string]any{
		"decision": "update", "base_sha": baseSHA, "base_tree_digest": publish.TreeDigest(r.tree),
		"operations": []any{
			map[string]any{"op": "replace", "path": "events/movement-lifecycle.md", "old_digest": curator.DigestOf(page), "claim_ids": []string{"c1"},
				"hunks": []any{map[string]any{"old": pageOld, "new": strings.ReplaceAll(pageOld, "`movementId`", "`eventId`")}}},
			map[string]any{"op": "replace", "path": "skills/movement-event-dedupe/SKILL.md", "old_digest": curator.DigestOf(skill), "claim_ids": []string{"c1"},
				"hunks": []any{map[string]any{"old": skillOld, "new": strings.ReplaceAll(skillOld, "`movementId`", "`eventId`")}}},
		},
		"claims": []any{map[string]any{"id": "c1", "subject": "movement-lifecycle-v1 consumers", "predicate": "deduplicate by", "value": "eventId", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": readme.ID, "digest": readme.Digest, "quote": "external consumers must deduplicate by `eventId`"}}}},
		"rationale": "The recorded contract README names eventId.", "uncertainty": "none", "risk": "low",
		"evaluation_intent": map[string]any{"case_ids": []string{caseID}},
	}
}
