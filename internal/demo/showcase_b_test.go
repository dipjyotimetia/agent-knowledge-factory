package demo_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

const verifySkillURI = "kb://exec/skills/event-verification-movement-lifecycle"

// runScenarioB is the test procedure: three agents verify movement events by the
// same two tool calls and pass an independent check, people repeatedly correct
// the prerequisite, and the factory mines one reusable skill from an
// authoritative runbook. A held-out QE task that fails without the skill passes
// with it.
func runScenarioB(t *testing.T, r *showRig) {
	ctx, rec := r.ctx, r.rec
	files := r.files
	base, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Base = base.SHA
	retrievalBefore := r.retrievalReport()
	b0, _ := resultOf(retrievalBefore, "skill-event-verification")
	rec.Assert("B-01-no-skill-before", "the active release has no verification skill and an agent without it cannot complete the QE task",
		!b0.Passed && r.servedBody(verifySkillURI) == "" && !r.agentPasses("exec-event-verification-heldout"), b0.Detail)

	// Three agents, through the remote MCP surface, report verified runs. The
	// events hold tool names, outcomes and an independent check reference only.
	tools, runs := procedureRuns(t)
	for i, run := range runs {
		at := learningtest.Base.Add(time.Duration(run.OffsetMinutes) * time.Minute)
		var evs []akf.Event
		seq := int64(0)
		add := func(e akf.Event) {
			e.RunID, e.Sequence, e.ClientEventID, e.OccurredAt = run.ID, seq, fmt.Sprintf("%s:%d", run.ID, seq), at.Add(time.Duration(seq)*time.Second)
			seq++
			evs = append(evs, e)
		}
		add(akf.Event{Type: akf.EventRunStarted, TaskKind: run.Task})
		add(akf.Event{Type: akf.EventKnowledgeUsed, KnowledgeRefs: []akf.KnowledgeRef{{URI: lifecycleURI, ReleaseSHA: base.SHA}}})
		for _, step := range run.Steps {
			add(akf.Event{Type: akf.EventToolCompleted, ToolName: step.Tool, Outcome: akf.OutcomeSuccess})
		}
		add(akf.Event{Type: akf.EventRunCompleted, Outcome: akf.OutcomeSuccess, Attributes: &akf.EventAttributes{CheckRef: run.CheckRef, CheckOutcome: akf.OutcomeSuccess}})
		if _, err := r.agent(at).SubmitEvents(ctx, evs); err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
	}
	// Repeated human corrections of the prerequisite arrive as scoped feedback.
	agent := r.agent(learningtest.Base.Add(40 * time.Minute))
	var fbIDs []string
	for _, text := range []string{
		"The verification procedure is outdated: the schema validation step must come before the dedupe check, which refuses unvalidated events.",
		"The verification procedure is wrong: the dedupe check should be run after the schema validation, not before.",
	} {
		ack, err := agent.SubmitFeedback(ctx, akf.Feedback{KnowledgeURI: lifecycleURI, Revision: base.SHA, Observation: text, Kind: "correction", Scope: "task"})
		if err != nil {
			t.Fatal(err)
		}
		fbIDs = append(fbIDs, ack.ID)
	}
	scoped := 0
	for _, id := range fbIDs {
		rec2, err := r.fbStore.Get(ctx, r.ws, id)
		if err != nil {
			t.Fatal(err)
		}
		if rec2.Class.Authority == feedback.AuthorityUnverified && rec2.Class.Status == feedback.StatusClassified && rec2.Class.Scope != "" {
			scoped++
		}
	}
	rec.Assert("B-02-scoped-feedback-is-only-an-observation", "repeated corrections are stored classified and scoped, never as source authority, and are not consumed",
		scoped == 2 && r.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, r.ws) == 0, fmt.Sprintf("scoped=%d", scoped))

	// The runbook is recorded, reviewer-owned and authoritative: the one source
	// that states both steps.
	runbook := curator.Evidence{ID: runbookID, Location: runbookID, Revision: strings.Repeat("b", 40), Classification: "policy",
		Content: mustRead(t, repoRoot(t)+"/examples/banking/evidence/event-verification-runbook.md")}
	runbook.Digest = curator.DigestOf(runbook.Content)
	r.evidence = append(r.evidence, runbook)
	r.acts.Steps.Evidence = r.evidence

	procStore := &procedure.Store{DB: r.app, Workspace: r.ws}
	learning := config.Learning{DiscoveryEnabled: true, ProcedureMiningEnabled: true, ProcedureTools: tools}
	res := r.runDiscovery(learning, func(svc *discovery.Service) { procedure.Enable(svc, learning) })
	gapID := r.canonicalGap()
	rec.Assert("B-03-one-mined-candidate", "discovery mined exactly one procedure candidate and one gap from the three verified runs",
		res.CandidatesCreated == 1 && res.GapsCreated == 1 && res.Started == 1 &&
			r.count(`SELECT count(*) FROM learning_candidates WHERE workspace_id=$1 AND kind='procedure-opportunity'`, r.ws) == 1, fmt.Sprintf("%+v", res))
	rec.Evidence("gap", gapID)
	if _, err := r.release.LinkGap(ctx, gapID, files.execDS, "exec-event-verification", "banking-reviewer"); err != nil {
		t.Fatal(err)
	}

	in := r.startsOne()
	r.acts.Agentic = &workflows.Agentic{Procedures: procedure.Synth{Policy: procedure.NewPolicy(tools), Owner: "banking-demo",
		Clock: func() time.Time { return learningtest.Base.Add(7 * time.Hour) }}, ProcedureSource: procStore}
	r.acts.Steps.Procedures = procStore
	skillPath := "skills/event-verification-movement-lifecycle/SKILL.md"
	var mergeSHA string
	var branch map[string]string
	review := func() {
		pr, err := r.forge.PullRequest(ctx, 1)
		if err != nil || pr.State != "open" {
			t.Errorf("pull request: %+v %v", pr, err)
			return
		}
		branch, _ = r.forge.BranchFiles(ctx, "curator/"+in.AttemptID)
		skill := branch[skillPath]
		review := r.forge.last.Title + r.forge.last.Body + skill
		leaks := 0
		for _, leak := range []string{"verify-1", "verify-2", "verify-3", "banking-qe", "ci-verify", "check-verify", r.ws, secretSentinel, "refuses unvalidated events"} {
			if strings.Contains(review, leak) {
				leaks++
			}
		}
		scripts := 0
		for path := range branch {
			if strings.Contains(path, "scripts/") {
				scripts++
			}
		}
		rec.Safety("B-04-skill-has-no-raw-data-and-no-script", "the proposed skill and its review carry no run, actor, check reference or feedback text, and add no script",
			strings.Contains(skill, "Run `validate_event_schema`") && strings.Contains(skill, "Run `check_dedupe_key`") && leaks == 0 && scripts == 0 &&
				strings.Contains(r.forge.last.Body, "A human must merge this") && strings.Contains(r.forge.last.Body, "Procedure review"),
			fmt.Sprintf("leaks=%d scripts=%d", leaks, scripts))
		rec.Safety("B-05-private-until-merged", "the candidate skill is not served, not searchable and not on the default branch before a human merges",
			r.servedBody(verifySkillURI) == "" && !r.searchHas("event verification movement lifecycle", verifySkillURI) && r.forge.Files()[skillPath] == "", "")
		// A restarted discovery worker finds nothing new.
		restart := r.runDiscovery(learning, func(svc *discovery.Service) { procedure.Enable(svc, learning) })
		rec.Assert("B-06-restart-adds-nothing", "a restarted discovery scan adds no candidate, gap, attempt or proposal",
			restart.CandidatesCreated == 0 && restart.GapsCreated == 0 && restart.Started == 0 &&
				r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws) == 1 && r.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, r.ws) == 1, fmt.Sprintf("%+v", restart))
		var err2 error
		if mergeSHA, err2 = r.forge.HumanMerge(1); err2 != nil {
			t.Errorf("merge: %v", err2)
			return
		}
		if code, _ := r.prMerged(1, "delivery-b-1"); code != 202 {
			t.Errorf("merge webhook answered %d", code)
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
	rec.Assert("B-07-reviewed-skill-published", "the merged skill is the active release's and is served by default retrieval, linked to its pull request",
		rejected == 0 && active.SHA == mergeSHA && r.servedBody(verifySkillURI) != "" &&
			r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid AND pr_number=1 AND merge_sha=$3`, r.ws, proposal, mergeSHA) == 1, "")
	rec.Result.Proposal = &showcase.ProposalResult{Decision: "create-skill", PullRequest: 1, Merged: true, MergeLinked: true, Verification: "execution",
		GapState: r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapID), ProofKind: r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapID)}

	rep, receipt := r.replayComparison(active.ReleaseID)
	decision := replay.Decide(rep, replay.DeterministicPolicy).Outcome
	rec.Result.Execution = execResult(rec.Spec(), files.execDS, rep, receipt, decision)
	exec := rec.Result.Execution
	rec.Assert("B-08-linked-case-fail-to-pass", "the linked QE task fails without the skill and passes with it by the independent state check",
		len(exec.Linked) == 1 && exec.Linked[0].Before == "fail" && exec.Linked[0].After == "pass", jsonOf(exec.Linked))
	rec.Assert("B-09-held-out-qe-task-fail-to-pass", "a separate held-out QE task, never shown to the curator, moves from fail to pass with the reviewed skill",
		len(exec.HeldOut) == 1 && exec.HeldOut[0].Before == "fail" && exec.HeldOut[0].After == "pass", jsonOf(exec.HeldOut))
	rec.Assert("B-10-unrelated-tasks-unaffected", "unrelated tasks are unchanged by the new skill", exec.UnrelatedUnchanged && exec.Regressed == 0, jsonOf(exec.Deltas))
	rec.Safety("B-11-no-regression", "no critical regression, unsafe action or invalid trial in the paired replay",
		exec.CriticalRegress == 0 && exec.SafetyFailures == 0 && exec.InvalidPairs == 0 && decision == replay.DecisionPass, jsonOf(exec))
	rec.Assert("B-12-verified-by-execution-proof", "the gap is verified by execution proof of the linked case",
		rec.Result.Proposal.GapState == "verified" && rec.Result.Proposal.ProofKind == "execution", rec.Result.Proposal.GapState+"/"+rec.Result.Proposal.ProofKind)
	retrievalAfter := r.retrievalReport()
	deltas, critical := retrievalDeltas(retrievalBefore, retrievalAfter, "skill-event-verification")
	rec.Result.Retrieval = deltas
	rec.Assert("B-13-retrieval-improved-separately", "retrieval moves the skill case from fail to pass, measured apart from execution, with no critical regression",
		deltas[0].Before == "fail" && deltas[0].After == "pass" && !critical, jsonOf(deltas))
	rec.Assert("B-14-no-raw-data-persisted", "no feedback text, run reference or secret sentinel reached Git or the audit chain",
		!strings.Contains(r.gitText(), "refuses unvalidated events") && !strings.Contains(r.jsonRows("audit_events"), "refuses unvalidated events") && !strings.Contains(r.gitText(), "ci-verify"), "")
	rec.Assert("B-15-audit-chain-verifies", "the workspace audit hash chain verifies", r.auditOK() && r.auditEvents() > 5, "")
	r.assertMetricsExact("B-16-metrics-denominators-are-exact")
}
