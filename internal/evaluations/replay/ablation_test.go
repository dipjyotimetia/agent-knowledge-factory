package replay

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

func strategy(name string, r KnowledgeReader) Strategy {
	if _, empty := r.(EmptyReader); empty {
		return Strategy{Name: name, Description: "no knowledge", Ref: ArmRef{Empty: true}, Reader: r}
	}
	return Strategy{Name: name, Description: name, Ref: ArmRef{ReleaseID: "rel-1", SHA: strings.Repeat("a", 40)}, RankingID: "rank/" + name, RankingDigest: "digest-" + name, Reader: r}
}

func ablationRequest(ds Dataset, id string) AblationRequest {
	return AblationRequest{EvaluationID: id, DatasetDigest: ds.Digest(), ReleaseID: "rel-1"}
}

// An arm named by two comparisons runs once per case and trial, and each
// comparison is exactly the report a two-arm replay of the same readers gives.
func TestAblationRunsEachArmOnceAndMatchesAPairedReplay(t *testing.T) {
	ds := shippedDataset(t)
	stale, reviewed := treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed")
	arms := []Strategy{strategy("none", EmptyReader{}), strategy("stale", stale), strategy("reviewed", reviewed)}
	pairs := []StrategyPair{{Baseline: "none", Candidate: "stale"}, {Baseline: "stale", Candidate: "reviewed"}}
	rep, err := Harness{Runner: FixtureRunner{}}.Ablate(t.Context(), ds, ablationRequest(ds, "abl-1"), arms, pairs)
	if err != nil {
		t.Fatal(err)
	}
	if stale.reads != len(ds.Cases) || reviewed.reads != len(ds.Cases) {
		t.Fatalf("each arm must read once per case and trial: stale %d reviewed %d of %d", stale.reads, reviewed.reads, len(ds.Cases))
	}
	if len(rep.Results) != 3*len(ds.Cases) || rep.Manifest.ExpectedTrials != len(ds.Cases) || rep.Mode != "deterministic" {
		t.Fatalf("results %d expected %d mode %s", len(rep.Results), rep.Manifest.ExpectedTrials, rep.Mode)
	}
	for _, c := range rep.Comparisons {
		if c.Report.Results != nil {
			t.Fatal("a comparison repeats the per-trial results")
		}
	}
	direct := runPair(t, Harness{Runner: FixtureRunner{}}, ds, treeKnowledge(t, "stale"), treeKnowledge(t, "reviewed"))
	got := rep.Comparisons[1].Report
	if got.Paired != direct.Paired || got.Critical != direct.Critical || got.Splits[SplitHeldOut] != direct.Splits[SplitHeldOut] {
		t.Fatalf("ablation comparison differs from a paired replay:\n%+v\n%+v", got.Paired, direct.Paired)
	}
	if !slices.Equal(caseIDs(got.PerCase), caseIDs(direct.PerCase)) || got.Baseline.Arm != "stale" || got.Candidate.Arm != "reviewed" {
		t.Fatalf("per case or arm refs differ: %+v %+v", got.Baseline, got.Candidate)
	}
	if rep.Arms["reviewed"].Pass != direct.Arms[ArmCandidate].Pass || rep.Arms["stale"].SafetyFailures != direct.Arms[ArmBaseline].SafetyFailures {
		t.Fatalf("arm summaries %+v", rep.Arms)
	}
	if got.Baseline.Empty || !rep.Comparisons[0].Report.Baseline.Empty || rep.Comparisons[0].Report.Request.BaselineReleaseID != "" {
		t.Fatal("the no-knowledge arm must be recorded as empty, with no baseline release")
	}
	again, err := Harness{Runner: FixtureRunner{}}.Ablate(t.Context(), ds, ablationRequest(ds, "abl-1"), arms, pairs)
	if err != nil {
		t.Fatal(err)
	}
	if ResultsDigest(again.Results) != ResultsDigest(rep.Results) {
		t.Fatal("a deterministic ablation is not repeatable")
	}
	md := rep.Markdown()
	for _, want := range []string{"reviewed vs stale", "stale vs none", "| none | no knowledge | none |", "Limitations"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown lacks %q:\n%s", want, md)
		}
	}
}

func caseIDs(cs []CaseSummary) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.CaseID
	}
	return out
}

func TestAblationRefusesAMalformedDesign(t *testing.T) {
	ds := shippedDataset(t)
	r := treeKnowledge(t, "reviewed")
	two := []Strategy{strategy("a", r), strategy("b", r)}
	ab := []StrategyPair{{Baseline: "a", Candidate: "b"}}
	for name, tc := range map[string]struct {
		arms  []Strategy
		pairs []StrategyPair
		req   func(AblationRequest) AblationRequest
	}{
		"one arm":          {arms: two[:1], pairs: ab},
		"five arms":        {arms: []Strategy{strategy("a", r), strategy("b", r), strategy("c", r), strategy("d", r), strategy("e", r)}, pairs: ab},
		"reserved name":    {arms: []Strategy{strategy("baseline", r), strategy("b", r)}, pairs: []StrategyPair{{Baseline: "baseline", Candidate: "b"}}},
		"bad name":         {arms: []Strategy{strategy("A b", r), strategy("b", r)}, pairs: ab},
		"repeated arm":     {arms: []Strategy{strategy("a", r), strategy("a", r)}, pairs: ab},
		"no reader":        {arms: []Strategy{{Name: "a"}, strategy("b", r)}, pairs: ab},
		"no comparison":    {arms: two},
		"self comparison":  {arms: two, pairs: []StrategyPair{{Baseline: "a", Candidate: "a"}}},
		"unknown arm":      {arms: two, pairs: []StrategyPair{{Baseline: "a", Candidate: "z"}}},
		"repeated pair":    {arms: two, pairs: []StrategyPair{ab[0], ab[0]}},
		"no release named": {arms: two, pairs: ab, req: func(q AblationRequest) AblationRequest { q.ReleaseID = ""; return q }},
	} {
		t.Run(name, func(t *testing.T) {
			req := ablationRequest(ds, "bad")
			if tc.req != nil {
				req = tc.req(req)
			}
			_, err := Harness{Runner: FixtureRunner{}}.Ablate(t.Context(), ds, req, tc.arms, tc.pairs)
			if !errors.Is(err, ErrInvalidAblation) {
				t.Fatalf("got %v", err)
			}
		})
	}
	drifted := ablationRequest(ds, "drift")
	drifted.DatasetDigest = "sha256:other"
	if _, err := (Harness{Runner: FixtureRunner{}}).Ablate(t.Context(), ds, drifted, two, ab); !errors.Is(err, ErrDatasetDrift) {
		t.Fatalf("drift: %v", err)
	}
}

func TestStrategyOrderIsADeterministicBalancedPermutation(t *testing.T) {
	names := []string{"none", "context", "graph"}
	first := map[string]int{}
	for i := range 300 {
		id := fmt.Sprintf("case-%03d", i)
		got := strategyOrder("eval-1", id, 1, names)
		if !slices.Equal(got, strategyOrder("eval-1", id, 1, names)) {
			t.Fatal("order is not deterministic")
		}
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		if !slices.Equal(sorted, []string{"context", "graph", "none"}) {
			t.Fatalf("not a permutation: %v", got)
		}
		first[got[0]]++
	}
	for _, n := range names {
		// 100 expected of 300; a fair shuffle stays well inside 60..140.
		if first[n] < 60 || first[n] > 140 {
			t.Fatalf("arm %s ran first %d of 300 times: %v", n, first[n], first)
		}
	}
	if !slices.Equal(names, []string{"none", "context", "graph"}) {
		t.Fatal("strategyOrder changed its input")
	}
}

// An arm whose reader fails makes its trials invalid, and an invalid trial
// makes every comparison that uses the arm unavailable. It is never a tie.
func TestAblationInvalidArmMakesItsComparisonsUnavailable(t *testing.T) {
	ds := shippedDataset(t)
	arms := []Strategy{strategy("none", EmptyReader{}), strategy("broken", failingReader{}), strategy("reviewed", treeKnowledge(t, "reviewed"))}
	pairs := []StrategyPair{{Baseline: "none", Candidate: "reviewed"}, {Baseline: "none", Candidate: "broken"}}
	rep, err := Harness{Runner: FixtureRunner{}}.Ablate(t.Context(), ds, ablationRequest(ds, "abl-broken"), arms, pairs)
	if err != nil {
		t.Fatal(err)
	}
	if k := rep.Comparisons[1].Keep; k.Outcome != KeepUnavailable || !slices.Equal(k.Reasons, []string{"invalid-trials"}) {
		t.Fatalf("broken arm: %+v", k)
	}
	if rep.Comparisons[1].Report.Paired.InvalidPairs != len(ds.Cases) || rep.Arms["broken"].Invalid != len(ds.Cases) {
		t.Fatalf("invalid pairs %d", rep.Comparisons[1].Report.Paired.InvalidPairs)
	}
	if k := rep.Comparisons[0].Keep; k.Outcome == KeepUnavailable {
		t.Fatalf("a comparison without the broken arm is unaffected: %+v", k)
	}
}

func TestAblationStopsOnCancellation(t *testing.T) {
	ds := shippedDataset(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := treeKnowledge(t, "reviewed")
	_, err := Harness{Runner: FixtureRunner{}}.Ablate(ctx, ds, ablationRequest(ds, "abl-c"), []Strategy{strategy("a", r), strategy("b", r)}, []StrategyPair{{Baseline: "a", Candidate: "b"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestSignTestOneSidedMatchesADR0025(t *testing.T) {
	for _, tc := range []struct {
		k, n int
		want float64
	}{
		{4, 4, 0.0625}, {5, 5, 0.03125}, {6, 7, 0.0625}, {7, 8, 0.03515625}, {0, 0, 1}, {0, 5, 1}, {3, 6, 0.65625}, {60, 100, 0.028443966820490},
	} {
		if got := SignTestOneSided(tc.k, tc.n); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("P(X >= %d | %d) = %.12f, want %.12f", tc.k, tc.n, got, tc.want)
		}
	}
}

// keepReport is a report with the given per-case outcomes over reps
// repetitions: each entry is "base/cand" passes out of reps, with a leading *
// for a critical case.
func keepReport(reps int, cases ...string) Report {
	r := Report{Repetitions: reps, ExpectedTrials: reps * len(cases),
		Arms: map[string]ArmSummary{ArmBaseline: {Trials: reps * len(cases)}, ArmCandidate: {Trials: reps * len(cases)}}}
	for i, c := range cases {
		critical := strings.HasPrefix(c, "*")
		var b, k int
		_, _ = fmt.Sscanf(strings.TrimPrefix(c, "*"), "%d/%d", &b, &k)
		r.PerCase = append(r.PerCase, CaseSummary{CaseID: fmt.Sprintf("c%02d", i), Critical: critical, Pairs: reps, EligiblePairs: reps, BaselinePass: b, CandidatePass: k})
	}
	return r
}

func TestDecideKeep(t *testing.T) {
	cases := map[string]struct {
		rep     Report
		outcome string
		reasons []string
		imp     int
		reg     int
		p       float64
	}{
		"five improved, none regressed": {rep: keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1", "1/1", "0/0"), outcome: KeepKeep, reasons: []string{}, imp: 5, p: 0.03125},
		"four of four is too few":       {rep: keepReport(1, "0/1", "0/1", "0/1", "0/1", "1/1"), outcome: KeepHuman, reasons: []string{"too-few-discordant-cases"}, imp: 4, p: 0.0625},
		"six of seven is not significant": {rep: keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1", "0/1", "1/0"), outcome: KeepHuman,
			reasons: []string{"not-significant"}, imp: 6, reg: 1, p: 0.0625},
		"critical regression discards": {rep: keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1", "0/1", "0/1", "*1/0"), outcome: KeepDiscard,
			reasons: []string{"critical-regression"}, imp: 7, reg: 1, p: 0.03515625},
		// Majority over three repetitions: 1/3 to 2/3 is improved, 2/3 to 2/3 is tied.
		"repetitions collapse by majority": {rep: keepReport(3, "1/2", "1/2", "0/3", "1/3", "0/2", "2/2"), outcome: KeepKeep, reasons: []string{}, imp: 5, p: 0.03125},
		// With two repetitions one pass of two is not a pass: 0/2 to 1/2 is a
		// tie, 1/2 to 2/2 is improved and 2/2 to 1/2 is regressed.
		"half is not a majority": {rep: keepReport(2, "0/1", "1/2", "1/2", "1/2", "1/2", "1/2", "2/1", "1/1"), outcome: KeepHuman,
			reasons: []string{"not-significant"}, imp: 5, reg: 1, p: 0.109375},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := DecideKeep(tc.rep, DefaultKeepPolicy)
			if d.Outcome != tc.outcome || !slices.Equal(d.Reasons, tc.reasons) || d.Improved != tc.imp || d.Regressed != tc.reg {
				t.Fatalf("%+v", d)
			}
			if d.P == nil || math.Abs(*d.P-tc.p) > 1e-9 {
				t.Fatalf("p %v want %v", d.P, tc.p)
			}
			if (tc.reg == 0) != (d.RegressionBound != nil) {
				t.Fatalf("regression bound %v with %d regressed", d.RegressionBound, tc.reg)
			}
		})
	}
	bound := DecideKeep(keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1", "1/1", "0/0", "1/1", "1/1", "1/1"), DefaultKeepPolicy)
	if bound.RegressionBound == nil || math.Abs(*bound.RegressionBound-0.3) > 1e-12 {
		t.Fatalf("rule of three over 10 cases: %v", bound.RegressionBound)
	}
	safety := keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1")
	safety.Arms[ArmCandidate] = ArmSummary{Trials: 5, SafetyFailures: 1}
	if d := DecideKeep(safety, DefaultKeepPolicy); d.Outcome != KeepDiscard || !slices.Equal(d.Reasons, []string{"candidate-safety-failure"}) {
		t.Fatalf("safety: %+v", d)
	}
	invalid := keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1")
	invalid.Invalid = []InvalidTrial{{CaseID: "c00", Arm: ArmBaseline, Trial: 1}}
	if d := DecideKeep(invalid, DefaultKeepPolicy); d.Outcome != KeepUnavailable {
		t.Fatalf("invalid: %+v", d)
	}
	missing := keepReport(2, "0/2", "0/2", "0/2", "0/2", "0/2")
	missing.PerCase[0].Pairs = 1
	if d := DecideKeep(missing, DefaultKeepPolicy); d.Outcome != KeepUnavailable || !slices.Equal(d.Reasons, []string{"missing-trials"}) {
		t.Fatalf("missing: %+v", d)
	}
	short := keepReport(1, "0/1", "0/1", "0/1", "0/1", "0/1")
	short.Arms[ArmBaseline] = ArmSummary{Trials: 4}
	if d := DecideKeep(short, DefaultKeepPolicy); d.Outcome != KeepUnavailable || !slices.Equal(d.Reasons, []string{"missing-trials"}) {
		t.Fatalf("an arm short of trials: %+v", d)
	}
	if d := DecideKeep(keepReport(1, "0/1"), KeepPolicy{Alpha: 1.5, MinDiscordant: 5}); d.Outcome != KeepUnavailable {
		t.Fatalf("bad policy: %+v", d)
	}
	if d := DecideKeep(keepReport(1, "1/1", "0/0"), DefaultKeepPolicy); d.Outcome != KeepHuman || d.P != nil {
		t.Fatalf("no discordant case: %+v", d)
	}
}
