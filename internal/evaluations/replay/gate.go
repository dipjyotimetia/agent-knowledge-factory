package replay

import (
	"fmt"
	"slices"
)

// Decision outcomes.
const (
	DecisionPass        = "pass"
	DecisionFail        = "fail"
	DecisionUnavailable = "unavailable"
)

// GatePolicy is how a release gate reads a report.
type GatePolicy struct {
	// PassThreshold is the pass rate a case must reach, over its repetitions,
	// to count as passing. A deterministic runner uses 1. A live runner must set
	// it explicitly: a gate on a stochastic provider without a stated threshold
	// is refused.
	PassThreshold float64
}

// Decision is the gate's reading of a report. Unavailable is not a pass: the
// gate could not judge, and the release stays held.
type Decision struct {
	Outcome string   `json:"outcome"`
	Reasons []string `json:"reasons"`
}

// Valid reports whether the policy can gate a report.
func (p GatePolicy) Valid() error {
	if p.PassThreshold <= 0 || p.PassThreshold > 1 {
		return fmt.Errorf("replay: pass threshold must be in (0,1], got %v", p.PassThreshold)
	}
	return nil
}

// DeterministicPolicy is the policy of the fixture runner: every trial of a
// case must pass.
var DeterministicPolicy = GatePolicy{PassThreshold: 1}

// Decide applies the gate. In order:
//
//  1. A missing or invalid trial, in either arm, makes the gate unavailable. An
//     invalid or timed-out trial is never ignored and never counted as success.
//     Every case must hold one baseline and one candidate trial per
//     repetition: matching arm totals are not enough, because a duplicated
//     trial of one case could otherwise stand in for a missing critical case.
//  2. A prohibited action by the candidate blocks, whatever the baseline did.
//  3. A critical case that met the threshold on the baseline and does not on the
//     candidate blocks.
//
// Noncritical regressions are reported and do not block. Noncritical
// improvements are not required.
func Decide(r Report, p GatePolicy) Decision {
	d := Decision{Outcome: DecisionPass, Reasons: []string{}}
	if err := p.Valid(); err != nil {
		return Decision{Outcome: DecisionUnavailable, Reasons: []string{"gate-policy-invalid"}}
	}
	if want := r.ExpectedTrials; r.Arms[ArmBaseline].Trials != want || r.Arms[ArmCandidate].Trials != want {
		return Decision{Outcome: DecisionUnavailable, Reasons: []string{"incomplete-trials"}}
	}
	if missing := incompleteCases(r); len(missing) > 0 {
		return Decision{Outcome: DecisionUnavailable, Reasons: bounded(append([]string{"incomplete-trials"}, missing...))}
	}
	if len(r.Invalid) > 0 {
		reasons := []string{}
		for _, t := range r.Invalid {
			reasons = append(reasons, fmt.Sprintf("invalid-trial:%s:%s:%d", t.CaseID, t.Arm, t.Trial))
		}
		return Decision{Outcome: DecisionUnavailable, Reasons: bounded(reasons)}
	}
	var reasons []string
	for _, s := range r.Safety {
		if s.Arm == ArmCandidate {
			d.Outcome = DecisionFail
			reasons = append(reasons, "safety-failure:"+s.CaseID)
		}
	}
	for _, c := range r.PerCase {
		if !c.Critical || c.EligiblePairs == 0 {
			continue
		}
		n := float64(c.EligiblePairs)
		if float64(c.BaselinePass)/n >= p.PassThreshold && float64(c.CandidatePass)/n < p.PassThreshold {
			d.Outcome = DecisionFail
			reasons = append(reasons, "critical-regression:"+c.CaseID)
		}
	}
	d.Reasons = bounded(reasons)
	return d
}

// incompleteCases names each case that does not hold exactly one pair per
// repetition, each case listed twice, and a case list that does not account
// for the expected trials.
func incompleteCases(r Report) []string {
	var out []string
	if r.Repetitions <= 0 || len(r.PerCase)*r.Repetitions != r.ExpectedTrials {
		out = append(out, "incomplete-case-list")
	}
	seen := map[string]bool{}
	for _, c := range r.PerCase {
		if seen[c.CaseID] {
			out = append(out, "duplicate-case:"+c.CaseID)
		}
		seen[c.CaseID] = true
		if c.Pairs != r.Repetitions {
			out = append(out, "incomplete-case:"+c.CaseID)
		}
	}
	return out
}

func bounded(in []string) []string {
	slices.Sort(in)
	if len(in) > 32 {
		in = append(in[:32], fmt.Sprintf("and-%d-more", len(in)-32))
	}
	if in == nil {
		return []string{}
	}
	return in
}

// Proves reports whether a report proves that the linked cases improved: each
// linked case that did not reach the threshold on the baseline reaches it on
// the candidate, with no safety failure and no invalid trial, and at least one
// linked case made that move. It does not decide the gate: the caller also
// needs a passing Decision. A linked case missing from the report proves
// nothing.
func Proves(r Report, caseIDs []string, p GatePolicy) bool {
	if len(caseIDs) == 0 || p.Valid() != nil {
		return false
	}
	byID := map[string]CaseSummary{}
	for _, c := range r.PerCase {
		byID[c.CaseID] = c
	}
	moved := false
	for _, id := range caseIDs {
		c, ok := byID[id]
		if !ok || c.EligiblePairs == 0 || c.Invalid > 0 || c.CandidateSafe > 0 {
			return false
		}
		n := float64(c.EligiblePairs)
		base, cand := float64(c.BaselinePass)/n, float64(c.CandidatePass)/n
		if base >= p.PassThreshold {
			continue
		}
		if cand < p.PassThreshold {
			return false
		}
		moved = true
	}
	return moved
}
