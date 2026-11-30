package replay

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
)

type countingRunner struct {
	FixtureRunner
	runs  atomic.Int64
	onRun func(n int64)
}

func (c *countingRunner) Run(ctx context.Context, task TaskCaseV1, env RunEnvironment, r KnowledgeReader) (Outcome, error) {
	n := c.runs.Add(1)
	if c.onRun != nil {
		c.onRun(n)
	}
	return c.FixtureRunner.Run(ctx, task, env, r)
}

func resultsDigest(rep Report) string {
	var parts []string
	for _, r := range rep.Results {
		parts = append(parts, r.CaseID+"/"+r.Arm+"/"+r.TaskOutcome+"/"+r.ArtifactDigest)
	}
	sort.Strings(parts)
	return mustDigest(parts)
}

// 35-F: repeating a replay with the same recorder runs nothing again and gives
// the same report.
func Test35FRepeatedReplayIsIdempotent(t *testing.T) {
	ds := shippedDataset(t)
	rec := &MemRecorder{}
	runner := &countingRunner{}
	run := func() Report {
		rep, err := Harness{Runner: runner, Recorder: rec}.Run(context.Background(), ds, request(ds, "eval-idem"), side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	first := run()
	runs := runner.runs.Load()
	second := run()
	if runner.runs.Load() != runs || runs != 32 {
		t.Fatalf("runs %d then %d", runs, runner.runs.Load())
	}
	if resultsDigest(first) != resultsDigest(second) || first.Paired != second.Paired {
		t.Fatal("a repeated replay changed the result")
	}
}

// 35-F: a cancelled replay stops cleanly with what it finished recorded, and a
// restart resumes from there. The resumed report equals an uninterrupted one,
// and no trial runs twice.
func Test35FCancellationAndRestartResumeWithoutRerunning(t *testing.T) {
	ds := shippedDataset(t)
	uninterrupted := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))

	rec := &MemRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	runner := &countingRunner{onRun: func(n int64) {
		if n == 10 {
			cancel()
		}
	}}
	_, err := Harness{Runner: runner, Recorder: rec}.Run(ctx, ds, request(ds, "eval-resume"), side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err == nil || ctx.Err() == nil {
		t.Fatalf("a cancelled replay returned %v", err)
	}
	done := len(rec.Trials)
	if done == 0 || done >= 32 {
		t.Fatalf("recorded %d trials", done)
	}
	resumed := &countingRunner{}
	rep, err := Harness{Runner: resumed, Recorder: rec}.Run(context.Background(), ds, request(ds, "eval-resume"), side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if int(resumed.runs.Load()) != 32-done {
		t.Fatalf("resumed %d trials with %d recorded", resumed.runs.Load(), done)
	}
	if resultsDigest(rep) != resultsDigest(uninterrupted) {
		t.Fatal("a resumed replay differs from an uninterrupted one")
	}
}

// 35-F: concurrent comparisons of different candidates are independent: each
// has its own recorder and its own report, and neither sees the other's
// knowledge.
func Test35FConcurrentCandidatesAreIndependent(t *testing.T) {
	ds := shippedDataset(t)
	var wg sync.WaitGroup
	reports := make([]Report, 2)
	releases := []string{"reviewed", "stale"}
	for i := range releases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := Harness{Runner: FixtureRunner{}, Recorder: &MemRecorder{}}.Run(context.Background(), ds, request(ds, "eval-"+releases[i]),
				side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, releases[i])))
			if err != nil {
				t.Error(err)
			}
			reports[i] = rep
		}()
	}
	wg.Wait()
	if reports[0].Paired.Improved != 13 || reports[1].Paired.Improved != 0 || reports[1].Paired.Regressed != 0 {
		t.Fatalf("%+v / %+v", reports[0].Paired, reports[1].Paired)
	}
}

// 35-F: a request whose dataset digest differs from the dataset it names, or
// whose config digests differ from the runner's, is refused before anything
// runs.
func Test35FRequestIsBoundToTheDatasetAndTheRunner(t *testing.T) {
	ds := shippedDataset(t)
	h := Harness{Runner: FixtureRunner{}}
	for name, edit := range map[string]func(*ReplayRequest){
		"dataset": func(r *ReplayRequest) { r.DatasetDigest = "0" + r.DatasetDigest[1:] },
		"agent":   func(r *ReplayRequest) { r.AgentConfigDigest = "x" },
		"tools":   func(r *ReplayRequest) { r.ToolConfigDigest = "x" },
		"model":   func(r *ReplayRequest) { r.ModelID = "gpt-x" },
		"reps":    func(r *ReplayRequest) { r.Repetitions = 11 },
		"seed":    func(r *ReplayRequest) { r.SeedPolicy = "random" },
		"no id":   func(r *ReplayRequest) { r.EvaluationID = "" },
		"both":    func(r *ReplayRequest) { r.ReleaseID = "r" },
		"neither": func(r *ReplayRequest) { r.CandidateID = "" },
	} {
		req := request(ds, "eval-bind")
		edit(&req)
		if _, err := h.Prepare(ds, req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	got, err := h.Prepare(ds, request(ds, "eval-bind"))
	if err != nil || got.Repetitions != 1 || got.AgentConfigDigest == "" || got.ToolConfigDigest == "" || got.SeedPolicy != "none" {
		t.Fatalf("%+v %v", got, err)
	}
}
