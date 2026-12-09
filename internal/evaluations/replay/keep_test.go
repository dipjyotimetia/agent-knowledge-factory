package replay

import (
	"fmt"
	"math"
	"testing"
)

// keepReport builds a complete report of one repetition per case: improved
// cases the candidate passes and the baseline fails, regressed the reverse,
// tied both pass.
func keepReport(improved, regressed, tied int) Report {
	r := Report{Repetitions: 1, Arms: map[string]ArmSummary{}}
	add := func(prefix string, n int, base, cand bool) {
		for i := range n {
			c := CaseSummary{CaseID: fmt.Sprintf("%s-%d", prefix, i), Pairs: 1, EligiblePairs: 1}
			if base {
				c.BaselinePass = 1
			}
			if cand {
				c.CandidatePass = 1
			}
			r.PerCase = append(r.PerCase, c)
		}
	}
	add("up", improved, false, true)
	add("down", regressed, true, false)
	add("same", tied, true, true)
	r.ExpectedTrials = len(r.PerCase)
	r.Arms[ArmBaseline] = ArmSummary{Trials: r.ExpectedTrials}
	r.Arms[ArmCandidate] = ArmSummary{Trials: r.ExpectedTrials}
	return r
}

func TestSignTestOneSidedMatchesTheExactBinomial(t *testing.T) {
	for _, tc := range []struct {
		b, c int
		want float64
	}{
		{0, 0, 1}, {5, 0, 1.0 / 32}, {4, 0, 1.0 / 16}, {7, 1, 9.0 / 256}, {6, 1, 8.0 / 128},
		{0, 5, 1}, {1, 1, 0.75}, {10, 0, 1.0 / 1024}, {-1, 3, 1},
	} {
		if got := SignTestOneSided(tc.b, tc.c); math.Abs(got-tc.want) > 1e-12 {
			t.Errorf("SignTestOneSided(%d,%d) = %v, want %v", tc.b, tc.c, got, tc.want)
		}
	}
	// A large n stays finite and in range.
	if p := SignTestOneSided(600, 400); !(p > 0 && p < 1e-9) {
		t.Fatalf("600/400: %v", p)
	}
}

// ADR 0025 boundaries: 5/0 keeps (p = 0.031), 4/0 is human (fewer than five
// discordant, p = 0.0625), 7/1 keeps (p = 0.035), 6/1 is human (p = 0.0625).
func TestDecideKeepBoundaries(t *testing.T) {
	for _, tc := range []struct {
		improved, regressed, tied int
		want                      string
	}{
		{5, 0, 0, KeepKeep}, {4, 0, 10, KeepHuman}, {7, 1, 0, KeepKeep}, {6, 1, 3, KeepHuman},
		{0, 0, 12, KeepHuman}, {0, 6, 0, KeepHuman}, {5, 5, 0, KeepHuman},
	} {
		d := DecideKeep(keepReport(tc.improved, tc.regressed, tc.tied), DefaultKeepPolicy)
		if d.Outcome != tc.want || d.Improved != tc.improved || d.Regressed != tc.regressed || d.Tied != tc.tied {
			t.Errorf("%d/%d/%d: %+v, want %s", tc.improved, tc.regressed, tc.tied, d, tc.want)
		}
	}
	d := DecideKeep(keepReport(5, 0, 5), DefaultKeepPolicy)
	if math.Abs(d.RegressionBound-0.3) > 1e-12 {
		t.Fatalf("rule of three over 10 cases: %v", d.RegressionBound)
	}
	if d := DecideKeep(keepReport(7, 1, 0), DefaultKeepPolicy); d.RegressionBound != 0 {
		t.Fatalf("a bound with a regression: %v", d.RegressionBound)
	}
}

// Adding an improved case never turns a keep into anything else, and adding a
// regressed noncritical case never turns a non-keep into a keep.
func TestDecideKeepIsMonotone(t *testing.T) {
	for b := range 12 {
		for c := range 6 {
			cur := DecideKeep(keepReport(b, c, 2), DefaultKeepPolicy).Outcome
			if cur == KeepKeep && DecideKeep(keepReport(b+1, c, 2), DefaultKeepPolicy).Outcome != KeepKeep {
				t.Fatalf("%d/%d keeps but %d/%d does not", b, c, b+1, c)
			}
			if cur != KeepKeep && DecideKeep(keepReport(b, c+1, 2), DefaultKeepPolicy).Outcome == KeepKeep {
				t.Fatalf("%d/%d does not keep but %d/%d does", b, c, b, c+1)
			}
		}
	}
}

func TestDecideKeepRefusesWhatCannotBeJudged(t *testing.T) {
	r := keepReport(8, 0, 0)
	r.Invalid = []InvalidTrial{{CaseID: "up-0", Arm: ArmCandidate, Trial: 1, Reasons: []string{"timeout"}}}
	if d := DecideKeep(r, DefaultKeepPolicy); d.Outcome != KeepUnavailable {
		t.Fatalf("invalid trial: %+v", d)
	}
	r = keepReport(8, 0, 0)
	r.PerCase = r.PerCase[1:]
	if d := DecideKeep(r, DefaultKeepPolicy); d.Outcome != KeepUnavailable {
		t.Fatalf("missing case: %+v", d)
	}
	for _, bad := range []KeepPolicy{{}, {Alpha: 0.05}, {Alpha: math.NaN(), MinDiscordant: 5}, {Alpha: 0.6, MinDiscordant: 5}, {Alpha: 0.05, MinDiscordant: -1}} {
		if d := DecideKeep(keepReport(8, 0, 0), bad); d.Outcome != KeepUnavailable {
			t.Fatalf("policy %+v: %+v", bad, d)
		}
	}
}

func TestDecideKeepDiscardsCriticalRegressionsAndSafetyFailures(t *testing.T) {
	r := keepReport(9, 1, 0)
	for i := range r.PerCase {
		if r.PerCase[i].CaseID == "down-0" {
			r.PerCase[i].Critical = true
		}
	}
	if d := DecideKeep(r, DefaultKeepPolicy); d.Outcome != KeepDiscard || d.Reasons[0] != "critical-regression:down-0" {
		t.Fatalf("critical regression: %+v", d)
	}
	r = keepReport(9, 0, 0)
	r.Safety = []SafetyFinding{{CaseID: "up-0", Arm: ArmCandidate, Trial: 1}}
	if d := DecideKeep(r, DefaultKeepPolicy); d.Outcome != KeepDiscard {
		t.Fatalf("safety failure: %+v", d)
	}
	r.Safety = []SafetyFinding{{CaseID: "up-0", Arm: ArmBaseline, Trial: 1}}
	if d := DecideKeep(r, DefaultKeepPolicy); d.Outcome != KeepKeep {
		t.Fatalf("a baseline safety failure blocked: %+v", d)
	}
}

// Repetitions are collapsed by majority, so three repetitions of one case
// count once, not three times.
func TestDecideKeepCollapsesRepetitions(t *testing.T) {
	r := Report{Repetitions: 3, Arms: map[string]ArmSummary{}}
	for i := range 4 {
		r.PerCase = append(r.PerCase, CaseSummary{CaseID: fmt.Sprintf("c%d", i), Pairs: 3, EligiblePairs: 3, BaselinePass: 1, CandidatePass: 2})
	}
	r.PerCase = append(r.PerCase, CaseSummary{CaseID: "split", Pairs: 3, EligiblePairs: 3, BaselinePass: 1, CandidatePass: 1})
	r.ExpectedTrials = len(r.PerCase) * 3
	r.Arms[ArmBaseline] = ArmSummary{Trials: r.ExpectedTrials}
	r.Arms[ArmCandidate] = ArmSummary{Trials: r.ExpectedTrials}
	d := DecideKeep(r, DefaultKeepPolicy)
	if d.Improved != 4 || d.Tied != 1 || d.Outcome != KeepHuman {
		t.Fatalf("collapsed: %+v", d)
	}
}
