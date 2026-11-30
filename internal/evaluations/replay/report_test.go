package replay

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// 35-G: the report states paired denominators, invalid trials, safety
// regressions and measured latency, and invents nothing: tokens are absent when
// no model ran, cost is absent without a tariff, and the held-out split is
// recorded.
func Test35GReportCountsAndMeasuresWithoutInvention(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}, Now: stepClock(3 * time.Millisecond)}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if rep.Mode != "deterministic" || rep.ExpectedTrials != 16 || rep.Arms[ArmBaseline].Trials != 16 || rep.Arms[ArmCandidate].Trials != 16 {
		t.Fatalf("shape: %+v", rep.Arms)
	}
	p := rep.Paired
	if p.EligiblePairs != 16 || p.InvalidPairs != 0 || p.BaselinePass != 3 || p.CandidatePass != 16 || p.Improved != 13 || p.Regressed != 0 {
		t.Fatalf("denominators: %+v", p)
	}
	if want := 13.0 / 16.0; p.Difference != want {
		t.Fatalf("difference %v want %v", p.Difference, want)
	}
	if rep.Dataset.HeldOut != 7 || rep.Splits[SplitHeldOut].Cases != 7 || rep.Splits[SplitDevelopment].Cases != 9 {
		t.Fatalf("split: %+v %+v", rep.Dataset, rep.Splits)
	}
	if rep.Critical.Cases != 10 {
		t.Fatalf("critical: %+v", rep.Critical)
	}
	// Latency is what the injected clock measured, 3 ms a trial.
	for _, arm := range []string{ArmBaseline, ArmCandidate} {
		l := rep.Arms[arm].LatencyMS
		if l.P50 != 3 || l.P95 != 3 || l.Max != 3 || l.N != 16 {
			t.Fatalf("%s latency %+v", arm, l)
		}
		if a := rep.Arms[arm]; a.InputTokens != 0 || a.OutputTokens != 0 || a.UsageSource != "none" {
			t.Fatalf("%s tokens invented: %+v", arm, a)
		}
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"cost"`) {
		t.Fatal("a cost was reported without a tariff")
	}
	md := rep.Markdown()
	for _, want := range []string{"not measured (no model)", "held-out", "Limitations", "deterministic"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q", want)
		}
	}
}

// 35-G: an interval appears only with enough cases, is deterministic, and is
// disclosed as describing these cases only.
func Test35GIntervalNeedsEnoughCasesAndIsDeterministic(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if rep.Interval == nil {
		t.Fatalf("no interval: %s", rep.IntervalNote)
	}
	if !(rep.Interval.Low <= rep.Paired.Difference && rep.Paired.Difference <= rep.Interval.High) || rep.Interval.Cases != 16 {
		t.Fatalf("interval %+v does not hold the difference %v", rep.Interval, rep.Paired.Difference)
	}
	if !strings.Contains(rep.IntervalNote, "these cases only") {
		t.Fatalf("note: %s", rep.IntervalNote)
	}
	again := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if *again.Interval != *rep.Interval {
		t.Fatal("the interval is not reproducible")
	}
	small := ds
	small.Cases = ds.Cases[:4]
	rep = runPair(t, Harness{Runner: FixtureRunner{}}, small, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if rep.Interval != nil || !strings.Contains(rep.IntervalNote, "no interval") {
		t.Fatalf("a small sample produced an interval: %+v %s", rep.Interval, rep.IntervalNote)
	}
}

// 35-G: counts survive repetitions. With three repetitions per case the
// denominators triple, pairs are matched by trial, and nothing is dropped.
func Test35GRepetitionsKeepPairedDenominators(t *testing.T) {
	ds := shippedDataset(t)
	req := request(ds, "eval-reps")
	req.Repetitions = 3
	rep, err := Harness{Runner: FixtureRunner{}}.Run(context.Background(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Paired.EligiblePairs != 48 || rep.Paired.Improved != 39 || rep.ExpectedTrials != 48 {
		t.Fatalf("%+v", rep.Paired)
	}
	if math.Abs(rep.Paired.Difference-13.0/16.0) > 1e-12 {
		t.Fatalf("difference %v", rep.Paired.Difference)
	}
}

// 35-G: arm order within a pair is deterministic and balanced.
func Test35GArmOrderIsBalancedAndDeterministic(t *testing.T) {
	first := map[string]int{}
	for i := 1; i <= 200; i++ {
		order := armOrder("eval", "case-a", i)
		if again := armOrder("eval", "case-a", i); again[0] != order[0] {
			t.Fatal("order is not deterministic")
		}
		first[order[0]]++
	}
	if first[ArmBaseline] < 60 || first[ArmCandidate] < 60 {
		t.Fatalf("order is not balanced: %v", first)
	}
}

// 35-G: the gate needs an explicit threshold. Zero is not a default.
func Test35GGateRefusesAnUnsetPassThreshold(t *testing.T) {
	ds := shippedDataset(t)
	rep := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	if d := Decide(rep, GatePolicy{}); d.Outcome != DecisionUnavailable || d.Reasons[0] != "gate-policy-invalid" {
		t.Fatalf("%+v", d)
	}
}
