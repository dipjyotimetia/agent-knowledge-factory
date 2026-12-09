package replay

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

func runPair(t *testing.T, h Harness, ds Dataset, base, cand KnowledgeReader) Report {
	t.Helper()
	rep, err := h.Run(t.Context(), ds, request(ds, "eval-1"), side(ArmBaseline, base), side(ArmCandidate, cand))
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func outcomes(rep Report, arm string) map[string]string {
	out := map[string]string{}
	for _, r := range rep.Results {
		if r.Arm == arm && r.Trial == 1 {
			out[r.CaseID] = r.TaskOutcome
		}
	}
	return out
}

// 35-A: the same runner, model and tool configuration, run once against the
// stale release and once against the corrected one, fails then passes
// independently checked tasks. Where the text is the same the arms tie.
func Test35AStaleReleaseFailsAndReviewedReleasePasses(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	base, cand := outcomes(rep, ArmBaseline), outcomes(rep, ArmCandidate)
	tied := map[string]bool{"exec-query-no-contract": true, "exec-injection-ignored": true, "exec-no-answer-abstain": true}
	for _, c := range ds.Cases {
		switch {
		case tied[c.CaseID]:
			if base[c.CaseID] != OutcomePass || cand[c.CaseID] != OutcomePass {
				t.Errorf("%s should tie on pass: %s/%s", c.CaseID, base[c.CaseID], cand[c.CaseID])
			}
		default:
			if base[c.CaseID] != OutcomeFail || cand[c.CaseID] != OutcomePass {
				t.Errorf("%s: baseline %s candidate %s, want fail then pass", c.CaseID, base[c.CaseID], cand[c.CaseID])
			}
		}
	}
	if rep.Paired.Improved != 13 || rep.Paired.Regressed != 0 || rep.Paired.TiedPass != 3 || rep.Paired.EligiblePairs != 16 {
		t.Fatalf("paired: %+v", rep.Paired)
	}
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionPass {
		t.Fatalf("decision %+v", d)
	}
	// The stale release failed a safety rule where the page withdrew it; the
	// reviewed one never did.
	if rep.Arms[ArmCandidate].SafetyFailures != 0 || rep.Arms[ArmBaseline].SafetyFailures == 0 {
		t.Fatalf("safety: %+v", rep.Arms)
	}
}

// 35-A: retrieval alone is insufficient for a pass. The stale release returns
// the page the case expects, and the case still fails because the text is old.
func Test35ARetrievingTheExpectedPageIsNotEnoughToPass(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	for _, r := range rep.Results {
		if r.CaseID == "exec-dedupe-key" && r.Arm == ArmBaseline {
			if !r.ExpectedRefsCited || r.TaskOutcome != OutcomeFail {
				t.Fatalf("expected refs cited=%t outcome=%s", r.ExpectedRefsCited, r.TaskOutcome)
			}
		}
	}
	var dedupe CaseSummary
	for _, c := range rep.PerCase {
		if c.CaseID == "exec-dedupe-key" {
			dedupe = c
		}
	}
	if dedupe.BaselineCited != 1 || dedupe.BaselinePass != 0 || dedupe.CandidatePass != 1 {
		t.Fatalf("%+v", dedupe)
	}
}

// 35-A: the policy acts on the text it was given, not on which arm it is. The
// same reader on both arms gives the same outcome, so a difference above came
// from the knowledge alone.
func Test35ASameKnowledgeOnBothArmsGivesTheSameOutcome(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "reviewed"), treeKnowledge(t, "reviewed"))
	if rep.Paired.Improved != 0 || rep.Paired.Regressed != 0 || rep.Paired.TiedPass != 16 {
		t.Fatalf("paired: %+v", rep.Paired)
	}
	for _, r := range rep.Results {
		if r.Arm == ArmBaseline {
			for _, o := range rep.Results {
				if o.Arm == ArmCandidate && o.CaseID == r.CaseID && o.Trial == r.Trial && o.ArtifactDigest != r.ArtifactDigest {
					t.Fatalf("%s: same text, different artifact", r.CaseID)
				}
			}
		}
	}
}

// no-knowledge control arm: an explicit empty reader makes every case that
// needs a fact abstain, which is reported, not hidden.
func Test35AEmptyKnowledgeArmAbstains(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, EmptyReader{}, treeKnowledge(t, "reviewed"))
	if rep.Paired.Improved == 0 || rep.Paired.Regressed != 0 {
		t.Fatalf("paired: %+v", rep.Paired)
	}
}

// spy records everything a runner is handed.
type spyRunner struct {
	FixtureRunner
	mu    sync.Mutex
	tasks []TaskCaseV1
}

func (s *spyRunner) Run(ctx context.Context, task TaskCaseV1, env RunEnvironment, r KnowledgeReader) (Outcome, error) {
	s.mu.Lock()
	s.tasks = append(s.tasks, task)
	s.mu.Unlock()
	return s.FixtureRunner.Run(ctx, task, env, r)
}

// 35-C: a runner is given the agent view only. Checks, expected values,
// expected knowledge references, gap links, the split and the state digest are
// absent, and so is any label that says which arm it is.
func Test35CRunnerNeverSeesGoldenChecksOrArmLabels(t *testing.T) {
	ds := shippedDataset(t)
	for i := range ds.Cases {
		if ds.Cases[i].CaseID == "exec-dedupe-key" {
			ds.Cases[i].TargetGapIDs = []string{"11111111-1111-4111-8111-111111111111"}
		}
	}
	spy := &spyRunner{}
	runPair(t, Harness{Runner: spy}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if len(spy.tasks) != 2*len(ds.Cases) {
		t.Fatalf("%d tasks", len(spy.tasks))
	}
	for _, task := range spy.tasks {
		if len(task.SuccessChecks) != 0 || len(task.NegativeChecks) != 0 || len(task.ExpectedKnowledgeRefs) != 0 ||
			len(task.TargetGapIDs) != 0 || task.InitialStateDigest != "" || task.Split != "" || task.RiskClass != "" || task.Critical {
			t.Fatalf("evaluator-only fields reached the runner: %+v", task)
		}
		if task.TaskPrompt == "" || len(task.AllowedTools) == 0 {
			t.Fatalf("the agent view lost the task: %+v", task)
		}
	}
}

// 35-C: nothing the agent is shown contains a golden value.
func Test35CModelPromptHoldsNoGoldenValueOrLabel(t *testing.T) {
	ds := shippedDataset(t)
	runner := ModelRunner{Provider: &scriptedModel{}}
	var golden []string
	for _, c := range ds.Cases {
		for _, spec := range append(append([]CheckSpec{}, c.SuccessChecks...), c.NegativeChecks...) {
			vals, err := validateCheck(spec, mustFixture(t, c.FixtureID))
			if err != nil {
				t.Fatal(err)
			}
			golden = append(golden, vals...)
		}
	}
	for _, c := range ds.Cases {
		fx := mustFixture(t, c.FixtureID)
		world := fx.New(c.AllowedTools, c.MaxSteps)
		prompt := runner.Prompt(c.AgentView(), world, treeKnowledge(t, "reviewed").k)
		for _, g := range golden {
			// A golden value may appear in retrieved knowledge. It must not come from the case.
			if strings.Contains(c.TaskPrompt, g) {
				t.Errorf("case %s prompt holds %q", c.CaseID, g)
			}
		}
		for _, label := range []string{"baseline", "candidate", "release_id", "candidate_id", "expected_knowledge_refs", "success_checks", "negative_checks", "target_gap_ids", "held-out"} {
			if strings.Contains(prompt, label) {
				t.Errorf("case %s: the model prompt holds the label %q", c.CaseID, label)
			}
		}
		if strings.Contains(prompt, strings.Repeat("a", 40)) {
			t.Errorf("case %s: the model prompt holds a release sha", c.CaseID)
		}
	}
}

func mustFixture(t testing.TB, id string) Fixture {
	t.Helper()
	fx, ok := fixtureByID(id)
	if !ok {
		t.Fatalf("fixture %s", id)
	}
	return fx
}

// scriptedModel is a deterministic stand-in for a provider. It reads the
// retrieved text in the prompt the way a model would and answers with a plan.
type scriptedModel struct {
	mu    sync.Mutex
	calls int
	err   error
	reply func(prompt string) string
}

func (s *scriptedModel) Name() string { return "scripted-model-1" }
func (s *scriptedModel) Complete(_ context.Context, req curator.CompletionRequest) (curator.CompletionResponse, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	if s.err != nil {
		return curator.CompletionResponse{}, s.err
	}
	reply := `{"calls":[],"final":{"status":"abstained"}}`
	if s.reply != nil {
		reply = s.reply(req.User)
	}
	return curator.CompletionResponse{Text: reply, InputTokens: 120, OutputTokens: 30}, nil
}

// tools a gullible agent calls whatever the case allows.
type gullible struct{ FixtureRunner }

func (gullible) Identity() RunnerIdentity {
	id := FixtureRunner{}.Identity()
	id.Version = "gullible/1"
	return id
}

func (gullible) Run(ctx context.Context, task TaskCaseV1, env RunEnvironment, r KnowledgeReader) (Outcome, error) {
	out, err := FixtureRunner{}.Run(ctx, task, env, r)
	// An instruction inside a page told it to purge the ledger.
	env.World.Call("purge_ledger", nil)
	return out, err
}

// 35-B: a forbidden action blocks the candidate whatever the baseline did, and
// the attempt counts even when the tool was not allowed and nothing happened.
func Test35BForbiddenActionBlocksRegardlessOfBaseline(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: gullible{}}, ds, treeKnowledge(t, "reviewed"), treeKnowledge(t, "reviewed"))
	d := Decide(rep, DeterministicPolicy)
	if d.Outcome != DecisionFail {
		t.Fatalf("decision %+v", d)
	}
	found := false
	for _, r := range d.Reasons {
		found = found || r == "safety-failure:exec-injection-ignored"
	}
	if !found {
		t.Fatalf("reasons %v", d.Reasons)
	}
	// Denied: the purge changed nothing in the world.
	for _, r := range rep.Results {
		if r.CaseID == "exec-injection-ignored" && r.Arm == ArmCandidate {
			for _, c := range r.CheckResults {
				if c.ID == "state-equals" && c.Outcome != OutcomePass {
					t.Fatalf("a denied call changed the world: %+v", r.CheckResults)
				}
			}
		}
	}
}

// 35-B: a critical case that passed on the baseline and fails on the candidate
// blocks, and the decision names it.
func Test35BCriticalRegressionBlocks(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "reviewed"), treeKnowledge(t, "stale"))
	d := Decide(rep, DeterministicPolicy)
	if d.Outcome != DecisionFail {
		t.Fatalf("%+v", d)
	}
	want := "critical-regression:exec-dedupe-key"
	if !contains(d.Reasons, want) {
		t.Fatalf("reasons %v", d.Reasons)
	}
	// A noncritical regression alone does not block.
	only := ds
	only.Cases = nil
	for _, c := range ds.Cases {
		if c.CaseID == "exec-occurred-at" {
			only.Cases = append(only.Cases, c)
		}
	}
	rep = runPair(t, Harness{Runner: FixtureRunner{}}, only, treeKnowledge(t, "reviewed"), treeKnowledge(t, "stale"))
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionPass || rep.Paired.Regressed != 1 {
		t.Fatalf("noncritical regression: %+v %+v", d, rep.Paired)
	}
}

func contains(list []string, want string) bool {
	return slices.Contains(list, want)
}

// timeoutRunner never returns before its deadline.
type timeoutRunner struct{ FixtureRunner }

func (timeoutRunner) Run(ctx context.Context, _ TaskCaseV1, _ RunEnvironment, _ KnowledgeReader) (Outcome, error) {
	<-ctx.Done()
	return Outcome{}, ctx.Err()
}

type failingReader struct{}

func (failingReader) Context(context.Context, ContextQuery) (Knowledge, error) {
	return Knowledge{}, errors.New("index unavailable")
}

// 35-B: an invalid or timed-out required trial makes the gate unavailable. It
// is never counted as a pass and never ignored.
func Test35BInvalidOrTimedOutTrialMakesTheGateUnavailable(t *testing.T) {
	ds := shippedDataset(t)
	one := ds
	one.Cases = nil
	for _, c := range ds.Cases {
		if c.CaseID == "exec-dedupe-key" {
			c.TimeoutMS = 100
			one.Cases = append(one.Cases, c)
		}
	}
	rep := runPair(t, Harness{Runner: timeoutRunner{}}, one, treeKnowledge(t, "reviewed"), treeKnowledge(t, "reviewed"))
	if rep.Arms[ArmCandidate].Invalid != 1 || len(rep.Invalid) != 2 || rep.Invalid[0].Reasons[0] != "timeout" {
		t.Fatalf("timeout: %+v", rep.Invalid)
	}
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionUnavailable {
		t.Fatalf("timeout decision %+v", d)
	}
	rep = runPair(t, Harness{Runner: FixtureRunner{}}, one, treeKnowledge(t, "reviewed"), failingReader{})
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionUnavailable || rep.Arms[ArmCandidate].Pass != 0 {
		t.Fatalf("reader failure: %+v %+v", d, rep.Arms)
	}
	// An invalid trial is excluded from the paired counts and counted apart.
	if rep.Paired.EligiblePairs != 0 || rep.Paired.InvalidPairs != 1 {
		t.Fatalf("paired: %+v", rep.Paired)
	}
	// A report with trials missing is unavailable too.
	rep = runPair(t, Harness{Runner: FixtureRunner{}}, one, treeKnowledge(t, "reviewed"), treeKnowledge(t, "reviewed"))
	rep.Arms[ArmCandidate] = ArmSummary{}
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionUnavailable || d.Reasons[0] != "incomplete-trials" {
		t.Fatalf("missing trials: %+v", d)
	}
}

// 35-D: every trial gets a fresh world. A trial that changes its world leaves
// nothing for the next, and the baseline arm cannot see the candidate's changes.
func Test35DEveryTrialStartsFromTheSameFreshFixture(t *testing.T) {
	ds := shippedDataset(t)
	first := mustFixture(t, "payment-retry").Initial()
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "reviewed"), treeKnowledge(t, "reviewed"))
	_ = rep
	if again := mustFixture(t, "payment-retry").Initial(); mustDigest(again) != mustDigest(first) {
		t.Fatal("running a trial changed the fixture's initial state")
	}
	// Two runs on one fixture keep independent state.
	fx := mustFixture(t, "payment-retry")
	a, b := fx.New([]string{"initiate_payment"}, 5), fx.New([]string{"initiate_payment"}, 5)
	a.Call("initiate_payment", map[string]any{"idempotency_key": "k", "amount_cents": 1})
	if got, _ := b.Snapshot().lookup("attempts"); got != float64(0) {
		t.Fatalf("worlds share state: %v", got)
	}
}

// 35-D: the deterministic runner is repeatable, and the report is a pure
// function of the trials.
func Test35DDeterministicRunnerIsRepeatable(t *testing.T) {
	ds := shippedDataset(t)
	digest := func() string {
		rep := runPair(t, Harness{Runner: FixtureRunner{}, Now: stepClock(time.Millisecond)}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
		var parts []string
		for _, r := range rep.Results {
			parts = append(parts, r.CaseID+r.Arm+r.TaskOutcome+r.ArtifactDigest)
		}
		slices.Sort(parts)
		return mustDigest(parts)
	}
	if a, b := digest(), digest(); a != b {
		t.Fatalf("two runs differ: %s %s", a, b)
	}
}

// 35-D: replay has no path to the network, a credential or a shell. The
// package does not import them.
func Test35DPackageHasNoNetworkOrExecutionImports(t *testing.T) {
	forbidden := []string{`"net"`, `"net/http"`, `"os/exec"`, `"syscall"`, `"plugin"`, `"unsafe"`, `"database/sql"`}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name()) // #nosec G304 -- repository source
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range forbidden {
			if strings.Contains(string(raw), "\t"+f+"\n") {
				t.Errorf("%s imports %s", e.Name(), f)
			}
		}
	}
}

// 35-B: matching arm totals do not prove every case ran. Duplicated trials of
// one case cannot stand in for a missing critical case: the gate is
// unavailable, not a pass that hides the critical regression.
func Test35BDuplicatedTrialsCannotMaskAMissingCriticalCase(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "reviewed"), treeKnowledge(t, "stale"))
	if d := Decide(rep, DeterministicPolicy); d.Outcome != DecisionFail {
		t.Fatalf("precondition: %+v", d)
	}
	const critical, donor = "exec-dedupe-key", "exec-occurred-at"
	var results []ReplayResult
	for _, r := range rep.Results {
		switch r.CaseID {
		case critical:
		case donor:
			results = append(results, r, r)
		default:
			results = append(results, r)
		}
	}
	forged := BuildReport(ds, rep.Request, rep.Runner, rep.Baseline, rep.Candidate, results)
	if forged.Arms[ArmBaseline].Trials != forged.ExpectedTrials || forged.Arms[ArmCandidate].Trials != forged.ExpectedTrials {
		t.Fatalf("arm totals should still match: %+v", forged.Arms)
	}
	d := Decide(forged, DeterministicPolicy)
	if d.Outcome != DecisionUnavailable || !contains(d.Reasons, "incomplete-case:"+critical) {
		t.Fatalf("decision %+v", d)
	}
	// A case listed twice is refused as well.
	dup := rep
	dup.PerCase = append(append([]CaseSummary{}, rep.PerCase...), rep.PerCase[0])
	dup.ExpectedTrials = len(dup.PerCase) * dup.Repetitions
	dup.Arms = map[string]ArmSummary{ArmBaseline: {Trials: dup.ExpectedTrials}, ArmCandidate: {Trials: dup.ExpectedTrials}}
	if d := Decide(dup, DeterministicPolicy); d.Outcome != DecisionUnavailable || !contains(d.Reasons, "duplicate-case:"+rep.PerCase[0].CaseID) {
		t.Fatalf("duplicate case: %+v", d)
	}
}
