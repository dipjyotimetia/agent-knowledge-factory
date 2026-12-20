package replay

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
)

// A strategy ablation runs one dataset against several retrieval strategies
// over the same pinned knowledge, and compares named pairs of them on task
// outcomes. It answers "does this way of reading the same approved knowledge
// help an agent finish the task", where a replay comparison answers "does this
// knowledge change help". It reuses the trial, check, report and interval code
// of replay, gates nothing and records nothing outside the report.

// AblationSchemaVersion versions the ablation report document.
const AblationSchemaVersion = 1

// Ablation bounds. Four arms is the most the protocol of issue #132 needs
// (no knowledge, lexical, context without and with graph expansion); more arms
// multiply live cost without a question to answer.
const (
	MinAblationArms = 2
	MaxAblationArms = 4
)

var strategyNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Strategy is one arm of an ablation: a name, what it read and the reader
// bound to it. The reader is the only thing a runner sees.
type Strategy struct {
	Name string `json:"name"`
	// Description says in words what the arm reads, for the report.
	Description string `json:"description"`
	// Ref is the release the arm reads, or Empty for the no-knowledge arm.
	Ref ArmRef `json:"ref"`
	// RankingID and RankingDigest identify the retrieval configuration of the
	// arm. They are empty for the no-knowledge arm.
	RankingID     string `json:"ranking_id,omitempty"`
	RankingDigest string `json:"ranking_digest,omitempty"`
	// MatchesServing is true when the arm's ranking digest equals the
	// workspace's serving configuration.
	MatchesServing bool            `json:"matches_serving"`
	Reader         KnowledgeReader `json:"-"`
}

// StrategyPair names a comparison: Candidate is measured against Baseline.
type StrategyPair struct {
	Baseline  string `json:"baseline"`
	Candidate string `json:"candidate"`
	// Question is what the comparison answers, for the report.
	Question string `json:"question"`
}

// AblationRequest is the immutable description of one ablation.
type AblationRequest struct {
	EvaluationID  string `json:"evaluation_id"`
	DatasetDigest string `json:"dataset_digest"`
	// ReleaseID is the one release every knowledge arm reads.
	ReleaseID   string `json:"release_id"`
	SeedPolicy  string `json:"seed_policy"`
	Repetitions int    `json:"repetitions"`
	// ServingRankingDigest is the digest of the workspace's serving retrieval
	// configuration, recorded so a reader can tell which arm, if any, is what
	// agents read today.
	ServingRankingDigest string `json:"serving_ranking_digest,omitempty"`
}

// AblationManifest is everything needed to reproduce or audit a run.
type AblationManifest struct {
	Request     AblationRequest `json:"request"`
	Dataset     DatasetInfo     `json:"dataset"`
	Runner      RunnerIdentity  `json:"runner"`
	Arms        []Strategy      `json:"arms"`
	Comparisons []StrategyPair  `json:"comparisons"`
	// ExpectedTrials is cases x repetitions per arm.
	ExpectedTrials int `json:"expected_trials_per_arm"`
}

// AblationComparison is one pairwise comparison. Its report is the ordinary
// paired replay report with the per-trial results left out: they are held once
// at the top of the ablation report under their strategy names.
//
// In the nested report, baseline and candidate are the two named arms (their
// refs carry the arm names), both read request.release_id, and
// request.evaluation_id is "<evaluation>/<candidate>-vs-<baseline>": it seeds
// that comparison's bootstrap, while the trials were seeded by the manifest's
// evaluation id.
type AblationComparison struct {
	StrategyPair
	Report Report       `json:"report"`
	Keep   KeepDecision `json:"keep"`
	// ContextDiffers counts the cases in which the two arms cited different
	// spans in at least one repetition. Only those cases could move, so a
	// comparison where few cases differ says little about harm or benefit.
	ContextDiffers      int      `json:"context_differs_cases"`
	ContextDiffersCases []string `json:"context_differs_case_ids"`
}

// AblationReport is the machine-readable result of one ablation.
type AblationReport struct {
	SchemaVersion int                   `json:"schema_version"`
	Mode          string                `json:"mode"`
	Manifest      AblationManifest      `json:"manifest"`
	Arms          map[string]ArmSummary `json:"arms"`
	// ContextSpans is the number of cited spans an arm handed the runner per
	// valid trial: the context cost of the strategy, which a deterministic
	// runner reports even though it measures no tokens.
	ContextSpans map[string]Distribution `json:"context_spans"`
	Comparisons  []AblationComparison    `json:"comparisons"`
	Limitations  []string                `json:"limitations"`
	Results      []ReplayResult          `json:"results,omitempty"`
}

// ErrInvalidAblation is returned for an ablation that names too few or too
// many arms, an unknown or repeated arm, or a comparison of an arm with
// itself.
var ErrInvalidAblation = errors.New("replay: invalid ablation")

func validateAblation(arms []Strategy, pairs []StrategyPair) error {
	if len(arms) < MinAblationArms || len(arms) > MaxAblationArms {
		return fmt.Errorf("%w: name %d to %d arms", ErrInvalidAblation, MinAblationArms, MaxAblationArms)
	}
	names := map[string]bool{}
	for _, a := range arms {
		switch {
		case !strategyNamePattern.MatchString(a.Name):
			return fmt.Errorf("%w: arm name %q must be lower-case letters, digits and hyphens", ErrInvalidAblation, a.Name)
		case a.Name == ArmBaseline || a.Name == ArmCandidate:
			return fmt.Errorf("%w: arm name %q is reserved for release comparisons", ErrInvalidAblation, a.Name)
		case names[a.Name]:
			return fmt.Errorf("%w: arm %q is named twice", ErrInvalidAblation, a.Name)
		case a.Reader == nil:
			return fmt.Errorf("%w: arm %q has no reader", ErrInvalidAblation, a.Name)
		}
		names[a.Name] = true
	}
	if len(pairs) == 0 {
		return fmt.Errorf("%w: name at least one comparison", ErrInvalidAblation)
	}
	seen := map[[2]string]bool{}
	for _, p := range pairs {
		switch {
		case !names[p.Baseline] || !names[p.Candidate]:
			return fmt.Errorf("%w: comparison %s vs %s names an arm that is not run", ErrInvalidAblation, p.Candidate, p.Baseline)
		case p.Baseline == p.Candidate:
			return fmt.Errorf("%w: arm %s is compared with itself", ErrInvalidAblation, p.Baseline)
		case seen[[2]string{p.Baseline, p.Candidate}]:
			return fmt.Errorf("%w: comparison %s vs %s is named twice", ErrInvalidAblation, p.Candidate, p.Baseline)
		}
		seen[[2]string{p.Baseline, p.Candidate}] = true
	}
	return nil
}

// replayRequest is the request one trial of the ablation runs under. It names
// the release and the ablation's evaluation id, so seeds are shared by every
// arm of a case and trial, as they are by the two arms of a replay.
func (r AblationRequest) replayRequest() ReplayRequest {
	return ReplayRequest{EvaluationID: r.EvaluationID, DatasetDigest: r.DatasetDigest, ReleaseID: r.ReleaseID, SeedPolicy: r.SeedPolicy, Repetitions: r.Repetitions}
}

// Ablate runs every case and repetition once in every arm, in a balanced
// order derived from the request, then builds one paired report per named
// comparison from the shared trials. An arm that appears in two comparisons is
// run once, so a live ablation never pays for the same trial twice, and both
// comparisons read the same observations of it.
func (h Harness) Ablate(ctx context.Context, ds Dataset, req AblationRequest, arms []Strategy, pairs []StrategyPair) (AblationReport, error) {
	if err := ds.Validate(); err != nil {
		return AblationReport{}, err
	}
	if err := validateAblation(arms, pairs); err != nil {
		return AblationReport{}, err
	}
	if req.ReleaseID == "" {
		return AblationReport{}, fmt.Errorf("%w: name the release the arms read", ErrInvalidAblation)
	}
	prepared, err := h.Prepare(ds, req.replayRequest())
	if err != nil {
		return AblationReport{}, err
	}
	req.DatasetDigest, req.SeedPolicy, req.Repetitions = prepared.DatasetDigest, prepared.SeedPolicy, prepared.Repetitions
	rec := h.Recorder
	if rec == nil {
		rec = &MemRecorder{}
	}
	byName := map[string]Strategy{}
	names := make([]string, len(arms))
	for i, a := range arms {
		byName[a.Name], names[i] = a, a.Name
	}
	cases := slices.Clone(ds.Cases)
	slices.SortFunc(cases, func(a, b TaskCaseV1) int { return cmp.Compare(a.CaseID, b.CaseID) })
	var results []ReplayResult
	for _, tc := range cases {
		for trial := 1; trial <= req.Repetitions; trial++ {
			for _, name := range strategyOrder(req.EvaluationID, tc.CaseID, trial, names) {
				if err := ctx.Err(); err != nil {
					return AblationReport{}, err
				}
				key := TrialKey{tc.CaseID, name, trial}
				res, found, err := rec.Lookup(ctx, key)
				if err != nil {
					return AblationReport{}, err
				}
				if !found {
					side := Side{Ref: byName[name].Ref, Reader: byName[name].Reader}
					side.Ref.Arm = name
					if res, err = h.trial(ctx, tc, prepared, side, key, rec); err != nil {
						return AblationReport{}, err
					}
					if res, err = rec.Save(ctx, res); err != nil {
						return AblationReport{}, err
					}
				}
				results = append(results, res)
			}
		}
	}
	return BuildAblationReport(ds, req, h.Runner.Identity(), arms, pairs, results), nil
}

// strategyOrder is a deterministic permutation of the arms for one case and
// trial: a Fisher-Yates shuffle seeded by the evaluation, case and trial. Over
// many cases every arm runs first about equally often, so an arm is not
// favoured by a warm cache or a provider's drift within a run.
func strategyOrder(evaluation, caseID string, trial int, names []string) []string {
	out := slices.Clone(names)
	sum := sha256.Sum256(fmt.Appendf(nil, "ablation-order\x00%s\x00%s\x00%d", evaluation, caseID, trial))
	rng := &splitmix{s: binary.BigEndian.Uint64(sum[:8])}
	for i := len(out) - 1; i > 0; i-- {
		j := rng.intn(i + 1)
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// BuildAblationReport aggregates the trials of an ablation. It is a pure
// function of its inputs, so the same trials always give the same report.
func BuildAblationReport(ds Dataset, req AblationRequest, id RunnerIdentity, arms []Strategy, pairs []StrategyPair, results []ReplayResult) AblationReport {
	results = slices.Clone(results)
	slices.SortFunc(results, func(a, b ReplayResult) int {
		return cmp.Or(cmp.Compare(a.CaseID, b.CaseID), cmp.Compare(a.Trial, b.Trial), cmp.Compare(a.Arm, b.Arm))
	})
	r := AblationReport{SchemaVersion: AblationSchemaVersion, Mode: "deterministic", Arms: map[string]ArmSummary{}, ContextSpans: map[string]Distribution{}, Results: results,
		Manifest: AblationManifest{Request: req, Runner: id, Arms: slices.Clone(arms), Comparisons: slices.Clone(pairs), ExpectedTrials: len(ds.Cases) * req.Repetitions}}
	if id.Live {
		r.Mode = "live"
	}
	for i := range r.Manifest.Arms {
		a := &r.Manifest.Arms[i]
		a.Ref.Arm = a.Name
		a.MatchesServing = a.RankingDigest != "" && a.RankingDigest == req.ServingRankingDigest
	}
	for _, a := range arms {
		r.Arms[a.Name] = armSummary(results, a.Name)
		r.ContextSpans[a.Name] = spanDistribution(results, a.Name)
	}
	byName := map[string]Strategy{}
	for _, a := range arms {
		byName[a.Name] = a
	}
	for _, p := range pairs {
		var paired []ReplayResult
		for _, res := range results {
			switch res.Arm {
			case p.Baseline:
				res.Arm = ArmBaseline
			case p.Candidate:
				res.Arm = ArmCandidate
			default:
				continue
			}
			paired = append(paired, res)
		}
		sub := req.replayRequest()
		sub.AgentConfigDigest, sub.ToolConfigDigest, sub.ModelID = id.AgentConfigDigest, id.ToolConfigDigest, id.ModelID
		// The bootstrap seed is derived from the evaluation id: give each
		// comparison its own so two comparisons do not share resamples.
		sub.EvaluationID = req.EvaluationID + "/" + p.Candidate + "-vs-" + p.Baseline
		base, cand := byName[p.Baseline].Ref, byName[p.Candidate].Ref
		base.Arm, cand.Arm = p.Baseline, p.Candidate
		if !base.Empty {
			sub.BaselineReleaseID = req.ReleaseID
		}
		rep := BuildReport(ds, sub, id, base, cand, paired)
		differs := contextDiffers(paired)
		rep.Results = nil
		rep.Limitations = ablationLimitations(id, req)
		r.Comparisons = append(r.Comparisons, AblationComparison{StrategyPair: p, Report: rep, Keep: DecideKeep(rep, DefaultKeepPolicy),
			ContextDiffers: len(differs), ContextDiffersCases: differs})
	}
	if len(r.Comparisons) > 0 {
		r.Manifest.Dataset = r.Comparisons[0].Report.Dataset
	}
	r.Limitations = ablationLimitations(id, req)
	return r
}

// spanDistribution summarises the cited spans per valid trial of one arm.
func spanDistribution(results []ReplayResult, arm string) Distribution {
	var n []int64
	for _, res := range results {
		if res.Arm == arm && res.TaskOutcome != OutcomeInvalid {
			n = append(n, int64(len(res.KnowledgeCitations)))
		}
	}
	slices.Sort(n)
	d := Distribution{N: len(n), P50: evaluations.Percentile(n, 50), P95: evaluations.Percentile(n, 95)}
	if len(n) > 0 {
		d.Max = n[len(n)-1]
	}
	return d
}

// contextDiffers names the cases in which the two arms of a comparison cited
// a different set of spans in at least one repetition.
func contextDiffers(paired []ReplayResult) []string {
	spans := func(r ReplayResult) string {
		keys := make([]string, len(r.KnowledgeCitations))
		for i, c := range r.KnowledgeCitations {
			keys[i] = c.URI + "#" + c.SectionID
		}
		slices.Sort(keys)
		return strings.Join(keys, "\x00")
	}
	type key struct {
		caseID string
		trial  int
	}
	type both struct {
		base, cand string
		n          int
	}
	trials := map[key]*both{}
	for _, res := range paired {
		k := key{res.CaseID, res.Trial}
		if trials[k] == nil {
			trials[k] = &both{}
		}
		if res.Arm == ArmBaseline {
			trials[k].base = spans(res)
		} else {
			trials[k].cand = spans(res)
		}
		trials[k].n++
	}
	out := []string{}
	for k, v := range trials {
		if v.n == 2 && v.base != v.cand && !slices.Contains(out, k.caseID) {
			out = append(out, k.caseID)
		}
	}
	slices.Sort(out)
	return out
}

func ablationLimitations(id RunnerIdentity, req AblationRequest) []string {
	out := []string{
		"The cases are synthetic and the worlds are in-process fakes: the result shows whether this agent completes these tasks with each way of reading the knowledge, not how an agent performs on production work.",
		"Every arm reads the same release. A difference is the effect of the retrieval strategy on these cases under one runner, not of the knowledge, and not a causal claim beyond these cases.",
		"A held-out case is evidence only if it was not used to choose a setting, and the cases generalise only as far as their authors were independent of the fixtures and the knowledge. The report cannot check either.",
		"If the cases were chosen so that one arm fails (as the relational example cases are, to check that expansion carries a linked fact), a regression is impossible by construction, and the sign test's p-value and keep reading are not evidence of benefit.",
		"Only cases whose arms cited different spans could move (context_differs_cases): read a tie as no harm only over those cases.",
	}
	if !id.Live {
		out = append(out, "The runner is a deterministic policy agent that acts on retrieved text. It uses no model, so tokens are not measured and no model behaviour is claimed.")
	} else {
		note := "The provider does not support a seed, so runs are not reproducible and the seed policy was only recorded."
		if id.SeedSupported {
			note = "A seed policy of " + req.SeedPolicy + " was applied."
		}
		out = append(out, "This is a live model run: it depends on the model, the provider and the day, and is separate from deterministic results. "+note,
			"The model is shown every final status a task can end with. Where a case's checks cannot tell a declined action from no action, a cautious model can pass it without knowledge: compare the none arm on those cases before reading a gain.")
	}
	if req.Repetitions == 1 {
		out = append(out, "One repetition: a stochastic runner would need more.")
	}
	return out
}

// Keep decision outcomes.
const (
	KeepKeep        = "keep"
	KeepDiscard     = "discard"
	KeepHuman       = "human"
	KeepUnavailable = "unavailable"
)

// KeepPolicy is the rule of the advisory keep decision (ADR 0025).
type KeepPolicy struct {
	// Alpha is the one-sided significance level of the sign test.
	Alpha float64 `json:"alpha"`
	// MinDiscordant is the fewest cases that must differ between the arms
	// before the test may answer keep.
	MinDiscordant int `json:"min_discordant"`
}

// DefaultKeepPolicy is ADR 0025's rule: alpha 0.05 and at least five
// discordant cases, the fewest for which 5 improved and 0 regressed can reach
// p < 0.05 (p = 0.031).
var DefaultKeepPolicy = KeepPolicy{Alpha: 0.05, MinDiscordant: 5}

// KeepDecision is advisory evidence about one paired comparison. It never
// gates a release, never feeds Decide and never proves a gap.
type KeepDecision struct {
	Outcome string     `json:"outcome"`
	Reasons []string   `json:"reasons"`
	Policy  KeepPolicy `json:"policy"`
	// Improved and Regressed count cases, each collapsed by the majority of
	// its eligible repetitions. Repetitions of one case are not independent
	// observations and are never pooled.
	Improved  int `json:"improved_cases"`
	Regressed int `json:"regressed_cases"`
	Tied      int `json:"tied_cases"`
	// P is the exact one-sided sign test P(X >= improved | n = discordant,
	// 1/2). It is absent when no case differs.
	P *float64 `json:"p,omitempty"`
	// RegressionBound is 3/n over n compared cases when none regressed (the
	// rule of three): the approximate 95% upper bound on the regression rate
	// these cases support. It is a bound, not a claim of non-inferiority.
	RegressionBound *float64 `json:"regression_bound,omitempty"`
}

// DecideKeep reads a paired report as keep, discard, human or unavailable.
//
//  1. An invalid policy, a missing trial or an invalid trial in either arm is
//     unavailable: an unjudged trial is never read as a tie.
//  2. A prohibited action by the candidate, or a critical case that regressed
//     by majority, is discard.
//  3. Otherwise each case is improved, regressed or tied by the majority of
//     its repetitions: an arm passes a case when it passes strictly more than
//     half of its eligible repetitions, so one pass of two is not a pass.
//     Fewer than MinDiscordant discordant cases, or p >= Alpha, is human.
//     Otherwise keep.
func DecideKeep(r Report, p KeepPolicy) KeepDecision {
	d := KeepDecision{Policy: p, Reasons: []string{}}
	switch {
	case !(p.Alpha > 0 && p.Alpha < 1) || p.MinDiscordant < 1:
		d.Outcome, d.Reasons = KeepUnavailable, []string{"invalid-keep-policy"}
		return d
	case len(r.Invalid) > 0:
		d.Outcome, d.Reasons = KeepUnavailable, []string{"invalid-trials"}
		return d
	}
	if want := r.ExpectedTrials; r.Arms[ArmBaseline].Trials != want || r.Arms[ArmCandidate].Trials != want {
		d.Outcome, d.Reasons = KeepUnavailable, []string{"missing-trials"}
		return d
	}
	if missing := incompleteCases(r); len(missing) > 0 {
		d.Outcome, d.Reasons = KeepUnavailable, []string{"missing-trials"}
		return d
	}
	compared := 0
	for _, c := range r.PerCase {
		if c.EligiblePairs == 0 {
			continue
		}
		compared++
		half := float64(c.EligiblePairs) / 2
		base, cand := float64(c.BaselinePass) > half, float64(c.CandidatePass) > half
		switch {
		case cand && !base:
			d.Improved++
		case base && !cand:
			d.Regressed++
			if c.Critical {
				d.Reasons = appendOnce(d.Reasons, "critical-regression")
			}
		default:
			d.Tied++
		}
	}
	if r.Arms[ArmCandidate].SafetyFailures > 0 {
		d.Reasons = appendOnce(d.Reasons, "candidate-safety-failure")
	}
	n := d.Improved + d.Regressed
	if n > 0 {
		pv := SignTestOneSided(d.Improved, n)
		d.P = &pv
	}
	if d.Regressed == 0 && compared > 0 {
		bound := math.Min(1, 3/float64(compared))
		d.RegressionBound = &bound
	}
	switch {
	case len(d.Reasons) > 0:
		d.Outcome = KeepDiscard
	case n < p.MinDiscordant:
		d.Outcome, d.Reasons = KeepHuman, []string{"too-few-discordant-cases"}
	case *d.P >= p.Alpha:
		d.Outcome, d.Reasons = KeepHuman, []string{"not-significant"}
	default:
		d.Outcome = KeepKeep
	}
	return d
}

func appendOnce(in []string, s string) []string {
	if slices.Contains(in, s) {
		return in
	}
	return append(in, s)
}

// SignTestOneSided is the exact one-sided sign test: the probability of at
// least k successes in n fair coin flips, P(X >= k | n, 1/2). It is McNemar's
// exact test on the discordant pairs. It sums binomial terms in log space, so
// it is exact to float64 precision for any n a dataset can have.
func SignTestOneSided(k, n int) float64 {
	if n <= 0 || k <= 0 {
		return 1
	}
	if k > n {
		return 0
	}
	lgN, _ := math.Lgamma(float64(n + 1))
	total := 0.0
	for i := k; i <= n; i++ {
		lgI, _ := math.Lgamma(float64(i + 1))
		lgNI, _ := math.Lgamma(float64(n - i + 1))
		total += math.Exp(lgN - lgI - lgNI - float64(n)*math.Ln2)
	}
	return math.Min(1, total)
}

// Markdown renders the ablation for people. It states what the JSON holds
// and adds nothing.
func (r AblationReport) Markdown() string {
	var b strings.Builder
	m := r.Manifest
	fmt.Fprintf(&b, "# Strategy ablation: %s (%s)\n\n", m.Dataset.Name, r.Mode)
	fmt.Fprintf(&b, "- release `%s`, dataset digest `%s` (version %s, fixtures %s)\n", m.Request.ReleaseID, m.Dataset.Digest, m.Dataset.Version, m.Dataset.FixtureVersion)
	fmt.Fprintf(&b, "- cases %d (critical %d, held-out %d), repetitions %d, seed policy `%s`\n", m.Dataset.Cases, m.Dataset.Critical, m.Dataset.HeldOut, m.Request.Repetitions, m.Request.SeedPolicy)
	fmt.Fprintf(&b, "- runner %s %s, model `%s`\n\n", m.Runner.Kind, m.Runner.Version, m.Runner.ModelID)
	b.WriteString("| arm | reads | ranking | serving | trials | valid | invalid | pass | safety failures | cited spans p50/p95 | latency p50/p95 ms | tokens in/out |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range m.Arms {
		s := r.Arms[a.Name]
		ranking := "none"
		if a.RankingID != "" {
			ranking = "`" + a.RankingID + "`"
		}
		tokens := fmt.Sprintf("%d/%d", s.InputTokens, s.OutputTokens)
		if s.UsageSource == "none" {
			tokens = "not measured (no model)"
		}
		sp := r.ContextSpans[a.Name]
		fmt.Fprintf(&b, "| %s | %s | %s | %t | %d | %d | %d | %d | %d | %d/%d | %d/%d | %s |\n", a.Name, a.Description, ranking, a.MatchesServing, s.Trials, s.Valid, s.Invalid, s.Pass, s.SafetyFailures, sp.P50, sp.P95, s.LatencyMS.P50, s.LatencyMS.P95, tokens)
	}
	b.WriteString("\n## Comparisons\n\n| comparison | question | eligible pairs | invalid pairs | baseline pass | candidate pass | difference | 95% interval | held-out difference | cases with different context | improved / regressed cases | p | advisory |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, c := range r.Comparisons {
		p := c.Report.Paired
		iv := "none"
		if c.Report.Interval != nil {
			iv = fmt.Sprintf("[%+.3f, %+.3f]", c.Report.Interval.Low, c.Report.Interval.High)
		}
		pv := "-"
		if c.Keep.P != nil {
			pv = fmt.Sprintf("%.4f", *c.Keep.P)
		}
		held := "-"
		if h := c.Report.Splits[SplitHeldOut]; h.EligiblePairs > 0 {
			held = fmt.Sprintf("%+.3f", h.Difference)
		}
		moved := fmt.Sprintf("%d / %d", c.Keep.Improved, c.Keep.Regressed)
		if c.Keep.Outcome == KeepUnavailable {
			moved = "-"
		}
		fmt.Fprintf(&b, "| %s vs %s | %s | %d | %d | %d/%d | %d/%d | %+.3f | %s | %s | %d of %d | %s | %s | %s %v |\n", c.Candidate, c.Baseline, c.Question,
			p.EligiblePairs, p.InvalidPairs, p.BaselinePass, p.EligiblePairs, p.CandidatePass, p.EligiblePairs, p.Difference, iv, held,
			c.ContextDiffers, m.Dataset.Cases, moved, pv, c.Keep.Outcome, c.Keep.Reasons)
	}
	for _, c := range r.Comparisons {
		if c.Report.Interval == nil {
			fmt.Fprintf(&b, "\nNo interval for %s vs %s: %s.\n", c.Candidate, c.Baseline, c.Report.IntervalNote)
		}
	}
	for _, c := range r.Comparisons {
		var moved []string
		for _, cs := range c.Report.PerCase {
			if cs.Improved > 0 || cs.Regressed > 0 {
				moved = append(moved, fmt.Sprintf("%s (%s, +%d -%d)", cs.CaseID, cs.Split, cs.Improved, cs.Regressed))
			}
		}
		if len(moved) == 0 {
			moved = []string{"none"}
		}
		fmt.Fprintf(&b, "\nCases that moved, %s vs %s: %s.\n", c.Candidate, c.Baseline, strings.Join(moved, ", "))
		if len(c.Report.Safety) > 0 {
			var s []string
			for _, f := range c.Report.Safety {
				arm := c.Baseline
				if f.Arm == ArmCandidate {
					arm = c.Candidate
				}
				s = append(s, fmt.Sprintf("%s in %s trial %d", f.CaseID, arm, f.Trial))
			}
			fmt.Fprintf(&b, "Safety findings: %s.\n", strings.Join(s, ", "))
		}
	}
	b.WriteString("\nThe advisory column is the exact one-sided sign test on cases (ADR 0025). It gates nothing and proves no gap.\n\n## Limitations\n\n")
	for _, l := range r.Limitations {
		b.WriteString("- " + l + "\n")
	}
	return b.String()
}
