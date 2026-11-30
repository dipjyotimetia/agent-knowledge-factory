package demo_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"go.temporal.io/sdk/testsuite"
)

// scenarioFns are the six scenarios of the showcase. Each drives public flows of
// a rig and records what it measured. The assertion IDs it records must be
// exactly the ones the manifest lists.
var scenarioFns = map[string]func(*testing.T, *showRig){
	"A": runScenarioA,
	"B": runScenarioB,
	"C": runScenarioC,
	"D": runScenarioD,
	"E": runScenarioE,
	"F": runScenarioF,
}

type scenarioEntry struct {
	once   sync.Once
	result showcase.ScenarioResult
}

var (
	scenarioMu      sync.Mutex
	scenarioEntries = map[string]*scenarioEntry{}
)

func entryFor(id string) *scenarioEntry {
	scenarioMu.Lock()
	defer scenarioMu.Unlock()
	e := scenarioEntries[id]
	if e == nil {
		e = &scenarioEntry{}
		scenarioEntries[id] = e
	}
	return e
}

// executeScenario builds a fresh rig and runs the scenario once. It is
// uncached: the determinism rerun calls it a second time.
func executeScenario(t *testing.T, id string) showcase.ScenarioResult {
	t.Helper()
	return executeScenarioWith(t, id, nil)
}

// executeScenarioWith is executeScenario with a hook that prepares the rig, for
// example to point its investigations at a live Temporal server.
func executeScenarioWith(t *testing.T, id string, prepare func(*showRig)) (result showcase.ScenarioResult) {
	t.Helper()
	files := loadShow(t)
	spec, ok := files.manifest.Scenario(id)
	if !ok {
		t.Fatalf("scenario %s is not in the manifest", id)
	}
	start := time.Now()
	r := newShowRig(t, spec)
	if prepare != nil {
		prepare(r)
	}
	defer func() {
		if t.Failed() && len(r.rec.Result.Failures) == 0 {
			r.rec.Result.Failures = append(r.rec.Result.Failures, "the scenario test failed before it recorded a result")
		}
		result = r.rec.Finish(spec, time.Since(start).Milliseconds())
	}()
	scenarioFns[id](t, r)
	return result
}

// showScenario runs a scenario once per test process and returns its result to
// every test that needs it. A result that failed fails the caller too.
func showScenario(t *testing.T, id string) showcase.ScenarioResult {
	t.Helper()
	e := entryFor(id)
	e.once.Do(func() { e.result = executeScenario(t, id) })
	if e.result.ID == "" {
		t.Fatalf("scenario %s did not complete", id)
	}
	if e.result.Status != showcase.StatusPassed {
		t.Fatalf("scenario %s %s:\n%s", id, e.result.Status, strings.Join(e.result.Failures, "\n"))
	}
	return e.result
}

// assertRecorded fails the test when a scenario recorded a failed assertion.
func assertRecorded(t *testing.T, res showcase.ScenarioResult, ids ...string) {
	t.Helper()
	for _, want := range ids {
		found := false
		for _, a := range res.Assertions {
			if a.ID == want {
				found = true
				if !a.Passed {
					t.Errorf("%s failed: %s", want, a.Detail)
				}
			}
		}
		if !found {
			t.Errorf("assertion %s was not recorded", want)
		}
	}
}

// ---- helpers shared by the scenarios ----------------------------------------

// agentPasses runs one execution case through the fixture runner against the
// release agents are served right now, reading through the same retrieval an
// agent uses. It is the independent check of a task: the world enforces the
// rule, not the knowledge.
func (r *showRig) agentPasses(caseID string) bool {
	r.t.Helper()
	ds := r.files.execDS
	one := ds
	one.Cases = nil
	for _, c := range ds.Cases {
		if c.CaseID == caseID {
			one.Cases = append(one.Cases, c)
		}
	}
	if len(one.Cases) != 1 {
		r.t.Fatalf("unknown execution case %s", caseID)
	}
	reader := r.servedReader()
	arm := func(name string) replay.Side {
		return replay.Side{Ref: replay.ArmRef{Arm: name, ReleaseID: "served"}, Reader: reader}
	}
	rep, err := replay.Harness{Runner: replay.FixtureRunner{}}.Run(r.ctx, one,
		replay.ReplayRequest{EvaluationID: "agent-" + caseID, DatasetDigest: one.Digest(), BaselineReleaseID: "served", CandidateID: "served"},
		arm(replay.ArmBaseline), arm(replay.ArmCandidate))
	if err != nil {
		r.t.Fatalf("agent run of %s: %v", caseID, err)
	}
	return rep.Arms[replay.ArmBaseline].Pass == 1
}

// investigate runs the investigation workflow of one attempt on the Temporal
// test environment against the real activities. review runs while the workflow
// waits for a human, exactly as a reviewer would act in the forge; the workflow
// is then told to re-check.
func (r *showRig) investigate(in investigation.Input, review func()) error {
	r.t.Helper()
	if r.live != nil {
		return r.investigateLive(in, review)
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(r.acts)
	env.RegisterDelayedCallback(func() {
		review()
		env.SignalWorkflow(workflows.SignalAttemptReview, false)
	}, 10*time.Minute)
	env.ExecuteWorkflow(workflows.InvestigateGapWorkflowV2, workflows.InvestigationRun{Input: in})
	if !env.IsWorkflowCompleted() {
		return errors.New("the investigation workflow did not complete")
	}
	return env.GetWorkflowError()
}

// startsOne returns the one attempt a scenario queued.
func (r *showRig) startsOne() investigation.Input {
	r.t.Helper()
	starts, err := r.store.Starts(r.ctx)
	if err != nil || len(starts) != 1 {
		r.t.Fatalf("starts = %v %v", starts, err)
	}
	return starts[0]
}

// branchFiles returns the files of the open pull request of an attempt.
func (r *showRig) branchFiles(in investigation.Input) map[string]string {
	r.t.Helper()
	files, err := r.forge.BranchFiles(r.ctx, "curator/"+in.AttemptID)
	if err != nil {
		r.t.Fatalf("branch of %s: %v", in.AttemptID, err)
	}
	return files
}

// published reports whether the default retrieval serves a URI right now.
func (r *showRig) servedBody(uri string) string {
	item, err := r.release.Index.Get(r.ctx, r.ws, uri, "")
	if err != nil {
		return ""
	}
	return item.Body
}

// searchHas reports whether a default search returns the URI.
func (r *showRig) searchHas(query, uri string) bool {
	hits, err := r.release.Index.Search(r.ctx, r.ws, query, "", 10)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, h := range hits {
		if h.URI == uri {
			return true
		}
	}
	return false
}

// diffLines counts the lines of the pull request that differ from the base tree
// for one path.
func changedLines(before, after string) (added, removed int) {
	old := map[string]int{}
	for _, l := range strings.Split(before, "\n") {
		old[l]++
	}
	for _, l := range strings.Split(after, "\n") {
		if old[l] > 0 {
			old[l]--
		} else {
			added++
		}
	}
	for _, n := range old {
		removed += n
	}
	return added, removed
}

// reportDir is where TestDemoV2 writes demo-report.json and the Markdown
// summary. Unset, it writes into the test's temporary directory.
func reportDir(t *testing.T) string {
	if dir := os.Getenv("AKF_DEMO_OUT"); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	return t.TempDir()
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

var _ = context.Background

// servedReader reads through the same retrieval an agent uses, from the release
// that is active right now.
func (r *showRig) servedReader() replay.RetrievalReader {
	return replay.RetrievalReader{Engine: retrieval.Engine{Config: retrieval.DefaultConfig()}, Source: retrieval.PublishedSource(r.release.Index, r.ws)}
}
