package replay

import (
	"fmt"
	"math/big"
)

// Keep outcomes. A keep decision is advisory evidence for a human reviewer
// (ADR 0025): it never gates a release, never feeds Decide and never
// satisfies Proves.
const (
	KeepKeep        = "keep"
	KeepDiscard     = "discard"
	KeepHuman       = "human"
	KeepUnavailable = "unavailable"
)

// KeepPolicy is how DecideKeep reads a report.
type KeepPolicy struct {
	// Alpha is the significance level of the one-sided sign test.
	Alpha float64
	// MinDiscordant is the fewest improved plus regressed cases a keep needs.
	// Below it the decision is human, whatever the p-value.
	MinDiscordant int
}

// DefaultKeepPolicy is α = 0.05 with at least 5 discordant cases: 5 improved
// and 0 regressed (p = 0.031) is the smallest result that keeps.
var DefaultKeepPolicy = KeepPolicy{Alpha: 0.05, MinDiscordant: 5}

// Valid reports whether the policy can read a report.
func (p KeepPolicy) Valid() error {
	if !(p.Alpha > 0 && p.Alpha <= 0.5) {
		return fmt.Errorf("replay: keep alpha must be in (0,0.5], got %v", p.Alpha)
	}
	if p.MinDiscordant < 1 || p.MinDiscordant > 1000 {
		return fmt.Errorf("replay: keep min discordant must be 1..1000, got %d", p.MinDiscordant)
	}
	return nil
}

// KeepDecision is the advisory reading of a paired comparison. Improved,
// Regressed and Tied count cases, not trials: each case is collapsed to one
// outcome by the majority of its repetitions, because repetitions of one case
// are not independent observations. PValue is the one-sided sign test of
// Improved against Regressed. RegressionBound is set when no case regressed:
// the approximate 95% upper bound (rule of three, 3/n) on the regression rate
// that n cases with no regression support. It is a bound, not a claim of
// non-inferiority.
type KeepDecision struct {
	Outcome         string   `json:"outcome"`
	Reasons         []string `json:"reasons"`
	Improved        int      `json:"improved"`
	Regressed       int      `json:"regressed"`
	Tied            int      `json:"tied"`
	PValue          float64  `json:"p_value"`
	RegressionBound float64  `json:"regression_bound,omitempty"`
}

// SignTestOneSided is the exact one-sided sign test (McNemar's exact form)
// on discordant pairs: P(X >= improved) for X ~ Binomial(improved+regressed,
// 1/2). With no discordant pair, or a negative count, it is 1.
func SignTestOneSided(improved, regressed int) float64 {
	if improved < 0 || regressed < 0 {
		return 1
	}
	n := improved + regressed
	if n == 0 {
		return 1
	}
	tail := new(big.Int)
	for k := improved; k <= n; k++ {
		tail.Add(tail, new(big.Int).Binomial(int64(n), int64(k)))
	}
	total := new(big.Int).Exp(big.NewInt(2), big.NewInt(int64(n)), nil)
	p, _ := new(big.Rat).SetFrac(tail, total).Float64()
	return p
}

// DecideKeep reads a paired report as a keep-or-discard decision. In order:
//
//  1. An invalid policy, a missing trial or an invalid trial in either arm is
//     unavailable: a comparison that could not be judged is never a keep.
//  2. A prohibited action by the candidate, or a critical case that the
//     baseline passed by majority and the candidate does not, is discard.
//  3. Fewer than MinDiscordant discordant cases, or a p-value at or above
//     Alpha, is human: the result does not decide it either way.
//  4. Otherwise keep.
func DecideKeep(r Report, p KeepPolicy) KeepDecision {
	d := KeepDecision{Reasons: []string{}, PValue: 1}
	if err := p.Valid(); err != nil {
		d.Outcome, d.Reasons = KeepUnavailable, []string{"keep-policy-invalid"}
		return d
	}
	if gate := Decide(r, DeterministicPolicy); gate.Outcome == DecisionUnavailable {
		d.Outcome, d.Reasons = KeepUnavailable, gate.Reasons
		return d
	}
	var discard []string
	for _, s := range r.Safety {
		if s.Arm == ArmCandidate {
			discard = append(discard, "safety-failure:"+s.CaseID)
		}
	}
	for _, c := range r.PerCase {
		base, cand := 2*c.BaselinePass > c.EligiblePairs, 2*c.CandidatePass > c.EligiblePairs
		switch {
		case c.EligiblePairs == 0:
			d.Tied++
		case cand && !base:
			d.Improved++
		case base && !cand:
			d.Regressed++
			if c.Critical {
				discard = append(discard, "critical-regression:"+c.CaseID)
			}
		default:
			d.Tied++
		}
	}
	d.PValue = SignTestOneSided(d.Improved, d.Regressed)
	if cases := d.Improved + d.Regressed + d.Tied; d.Regressed == 0 && cases > 0 {
		d.RegressionBound = 3 / float64(cases)
	}
	switch {
	case len(discard) > 0:
		d.Outcome, d.Reasons = KeepDiscard, bounded(discard)
	case d.Improved+d.Regressed < p.MinDiscordant:
		d.Outcome, d.Reasons = KeepHuman, []string{fmt.Sprintf("too-few-discordant:%d<%d", d.Improved+d.Regressed, p.MinDiscordant)}
	case !(d.PValue < p.Alpha):
		d.Outcome, d.Reasons = KeepHuman, []string{"not-significant"}
	default:
		d.Outcome, d.Reasons = KeepKeep, []string{"sign-test-significant"}
	}
	return d
}
