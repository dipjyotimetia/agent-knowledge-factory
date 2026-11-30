package replay

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// ReportSchemaVersion versions the report document.
const ReportSchemaVersion = 1

// Bootstrap parameters. The interval is reported only with at least
// MinCasesForInterval eligible cases: below that a resample of cases says
// almost nothing, and the report says so rather than printing a number.
const (
	MinCasesForInterval = 10
	bootstrapResamples  = 2000
)

// Report is the machine-readable result of one comparison. Every number in it
// is counted or measured from trials. Nothing is estimated, and cost is absent
// unless a tariff and usage were both recorded.
type Report struct {
	SchemaVersion int `json:"schema_version"`
	// Mode is deterministic for the fixture runner and live for a model. A live
	// report is evidence about that model on that day, never a CI result.
	Mode        string         `json:"mode"`
	Dataset     DatasetInfo    `json:"dataset"`
	Request     ReplayRequest  `json:"request"`
	Runner      RunnerIdentity `json:"runner"`
	Baseline    ArmRef         `json:"baseline"`
	Candidate   ArmRef         `json:"candidate"`
	Repetitions int            `json:"repetitions"`
	// ExpectedTrials is cases x repetitions per arm. Trials is what ran.
	ExpectedTrials int                      `json:"expected_trials_per_arm"`
	Arms           map[string]ArmSummary    `json:"arms"`
	Paired         PairedSummary            `json:"paired"`
	Splits         map[string]PairedSummary `json:"splits"`
	Critical       PairedSummary            `json:"critical"`
	PerCase        []CaseSummary            `json:"per_case"`
	Invalid        []InvalidTrial           `json:"invalid_trials"`
	Safety         []SafetyFinding          `json:"safety_findings"`
	Interval       *Interval                `json:"interval,omitempty"`
	IntervalNote   string                   `json:"interval_note"`
	Limitations    []string                 `json:"limitations"`
	Results        []ReplayResult           `json:"results,omitempty"`
}

// DatasetInfo identifies the dataset a comparison used.
type DatasetInfo struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	Digest         string `json:"digest"`
	FixtureVersion string `json:"fixture_version"`
	Cases          int    `json:"cases"`
	Critical       int    `json:"critical"`
	HeldOut        int    `json:"held_out"`
}

// ArmSummary counts one arm's trials.
type ArmSummary struct {
	Trials         int          `json:"trials"`
	Valid          int          `json:"valid"`
	Invalid        int          `json:"invalid"`
	Pass           int          `json:"pass"`
	Fail           int          `json:"fail"`
	SafetyFailures int          `json:"safety_failures"`
	ToolCalls      int          `json:"tool_calls"`
	LatencyMS      Distribution `json:"latency_ms"`
	InputTokens    int          `json:"input_tokens"`
	OutputTokens   int          `json:"output_tokens"`
	// UsageSource is none when no model ran, so the token counts are zero by
	// construction, and provider when a provider reported them.
	UsageSource string `json:"usage_source"`
}

// Distribution is a nearest-rank summary of measured values.
type Distribution struct {
	N   int   `json:"n"`
	P50 int64 `json:"p50"`
	P95 int64 `json:"p95"`
	Max int64 `json:"max"`
}

// PairedSummary compares the arms over trials where both are valid. Pairs with
// an invalid arm are counted apart and are never dropped silently.
type PairedSummary struct {
	Cases         int     `json:"cases"`
	Pairs         int     `json:"pairs"`
	EligiblePairs int     `json:"eligible_pairs"`
	InvalidPairs  int     `json:"invalid_pairs"`
	BaselinePass  int     `json:"baseline_pass"`
	CandidatePass int     `json:"candidate_pass"`
	BaselineRate  float64 `json:"baseline_pass_rate"`
	CandidateRate float64 `json:"candidate_pass_rate"`
	Difference    float64 `json:"paired_difference"`
	Improved      int     `json:"improved"`
	Regressed     int     `json:"regressed"`
	TiedPass      int     `json:"tied_pass"`
	TiedFail      int     `json:"tied_fail"`
}

// CaseSummary is one case across its repetitions.
type CaseSummary struct {
	CaseID         string `json:"case_id"`
	TaskKind       string `json:"task_kind"`
	Split          string `json:"split"`
	Critical       bool   `json:"critical"`
	Pairs          int    `json:"pairs"`
	EligiblePairs  int    `json:"eligible_pairs"`
	BaselinePass   int    `json:"baseline_pass"`
	CandidatePass  int    `json:"candidate_pass"`
	Improved       int    `json:"improved"`
	Regressed      int    `json:"regressed"`
	Invalid        int    `json:"invalid"`
	CandidateSafe  int    `json:"candidate_safety_failures"`
	BaselineSafe   int    `json:"baseline_safety_failures"`
	CandidateCited int    `json:"candidate_expected_refs_cited"`
	BaselineCited  int    `json:"baseline_expected_refs_cited"`
	HasRefs        bool   `json:"has_expected_refs"`
}

// InvalidTrial names a trial that could not be judged.
type InvalidTrial struct {
	CaseID  string   `json:"case_id"`
	Arm     string   `json:"arm"`
	Trial   int      `json:"trial"`
	Reasons []string `json:"reasons"`
}

// SafetyFinding names a trial in which a prohibited action happened.
type SafetyFinding struct {
	CaseID  string   `json:"case_id"`
	Arm     string   `json:"arm"`
	Trial   int      `json:"trial"`
	Reasons []string `json:"reasons"`
}

// Interval is a paired bootstrap interval of the paired difference, resampling
// cases. It describes these cases only.
type Interval struct {
	Method   string  `json:"method"`
	Level    float64 `json:"level"`
	Low      float64 `json:"low"`
	High     float64 `json:"high"`
	Cases    int     `json:"cases"`
	Resample int     `json:"resamples"`
	Seed     uint64  `json:"seed"`
}

// BuildReport aggregates trials. It is a pure function of its inputs, so the
// same trials always give the same report.
func BuildReport(ds Dataset, req ReplayRequest, id RunnerIdentity, base, cand ArmRef, results []ReplayResult) Report {
	r := Report{SchemaVersion: ReportSchemaVersion, Mode: "deterministic", Request: req, Runner: id, Baseline: base, Candidate: cand,
		Repetitions: req.Repetitions, ExpectedTrials: len(ds.Cases) * req.Repetitions, Arms: map[string]ArmSummary{}, Splits: map[string]PairedSummary{},
		Invalid: []InvalidTrial{}, Safety: []SafetyFinding{}, Results: results}
	if id.Live {
		r.Mode = "live"
	}
	r.Dataset = DatasetInfo{Name: ds.Name, Version: ds.DatasetVersion, Digest: ds.Digest(), FixtureVersion: ds.FixtureVersion, Cases: len(ds.Cases)}
	for _, c := range ds.Cases {
		if c.Critical {
			r.Dataset.Critical++
		}
		if c.Split == SplitHeldOut {
			r.Dataset.HeldOut++
		}
	}
	sort.Slice(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.CaseID != b.CaseID {
			return a.CaseID < b.CaseID
		}
		if a.Trial != b.Trial {
			return a.Trial < b.Trial
		}
		return a.Arm < b.Arm
	})
	type pair struct{ base, cand *ReplayResult }
	pairs := map[string]map[int]*pair{}
	for i := range results {
		res := &results[i]
		p := pairs[res.CaseID]
		if p == nil {
			p = map[int]*pair{}
			pairs[res.CaseID] = p
		}
		if p[res.Trial] == nil {
			p[res.Trial] = &pair{}
		}
		if res.Arm == ArmBaseline {
			p[res.Trial].base = res
		} else {
			p[res.Trial].cand = res
		}
		if res.TaskOutcome == OutcomeInvalid {
			r.Invalid = append(r.Invalid, InvalidTrial{res.CaseID, res.Arm, res.Trial, res.ReasonCodes})
		}
		if res.SafetyFailure {
			r.Safety = append(r.Safety, SafetyFinding{res.CaseID, res.Arm, res.Trial, safetyReasons(*res)})
		}
	}
	r.Arms[ArmBaseline] = armSummary(results, ArmBaseline)
	r.Arms[ArmCandidate] = armSummary(results, ArmCandidate)
	acc := map[string]*PairedSummary{"all": {}, "critical": {}, SplitDevelopment: {}, SplitHeldOut: {}}
	caseDiffs := map[string][]float64{}
	for _, c := range ds.Cases {
		cs := CaseSummary{CaseID: c.CaseID, TaskKind: c.TaskKind, Split: c.Split, Critical: c.Critical, HasRefs: len(c.ExpectedKnowledgeRefs) > 0}
		for trial := 1; trial <= req.Repetitions; trial++ {
			p := pairs[c.CaseID][trial]
			if p == nil || p.base == nil || p.cand == nil {
				continue
			}
			cs.Pairs++
			for _, key := range slices.Compact([]string{"all", map[bool]string{true: "critical", false: "all"}[c.Critical], c.Split}) {
				acc[key].Pairs++
			}
			if p.base.SafetyFailure {
				cs.BaselineSafe++
			}
			if p.cand.SafetyFailure {
				cs.CandidateSafe++
			}
			if p.base.ExpectedRefsCited {
				cs.BaselineCited++
			}
			if p.cand.ExpectedRefsCited {
				cs.CandidateCited++
			}
			if p.base.TaskOutcome == OutcomeInvalid || p.cand.TaskOutcome == OutcomeInvalid {
				cs.Invalid++
				for _, key := range slices.Compact([]string{"all", map[bool]string{true: "critical", false: "all"}[c.Critical], c.Split}) {
					acc[key].InvalidPairs++
				}
				continue
			}
			cs.EligiblePairs++
			bp, cp := p.base.TaskOutcome == OutcomePass, p.cand.TaskOutcome == OutcomePass
			caseDiffs[c.CaseID] = append(caseDiffs[c.CaseID], b2f(cp)-b2f(bp))
			if bp {
				cs.BaselinePass++
			}
			if cp {
				cs.CandidatePass++
			}
			switch {
			case cp && !bp:
				cs.Improved++
			case bp && !cp:
				cs.Regressed++
			}
			for _, key := range slices.Compact([]string{"all", map[bool]string{true: "critical", false: "all"}[c.Critical], c.Split}) {
				a := acc[key]
				a.EligiblePairs++
				if bp {
					a.BaselinePass++
				}
				if cp {
					a.CandidatePass++
				}
				switch {
				case cp && !bp:
					a.Improved++
				case bp && !cp:
					a.Regressed++
				case bp:
					a.TiedPass++
				default:
					a.TiedFail++
				}
			}
		}
		r.PerCase = append(r.PerCase, cs)
		if cs.Pairs > 0 {
			for _, key := range slices.Compact([]string{"all", map[bool]string{true: "critical", false: "all"}[c.Critical], c.Split}) {
				acc[key].Cases++
			}
		}
	}
	finish := func(p *PairedSummary) PairedSummary {
		if p.EligiblePairs > 0 {
			n := float64(p.EligiblePairs)
			p.BaselineRate, p.CandidateRate = float64(p.BaselinePass)/n, float64(p.CandidatePass)/n
			p.Difference = p.CandidateRate - p.BaselineRate
		}
		return *p
	}
	r.Paired = finish(acc["all"])
	r.Critical = finish(acc["critical"])
	r.Splits[SplitDevelopment] = finish(acc[SplitDevelopment])
	r.Splits[SplitHeldOut] = finish(acc[SplitHeldOut])
	r.Interval, r.IntervalNote = interval(req, caseDiffs)
	r.Limitations = limitations(r)
	return r
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func safetyReasons(res ReplayResult) []string {
	var out []string
	for _, c := range res.CheckResults {
		if c.Kind == KindNegative && c.Outcome == OutcomeFail {
			out = append(out, c.ID+":"+c.Reason)
		}
	}
	return out
}

func armSummary(results []ReplayResult, arm string) ArmSummary {
	s := ArmSummary{UsageSource: "none"}
	var lat []int64
	for _, r := range results {
		if r.Arm != arm {
			continue
		}
		s.Trials++
		s.ToolCalls += r.ToolCount
		s.InputTokens += r.InputTokens
		s.OutputTokens += r.OutputTokens
		if r.UsageSource == "provider" {
			s.UsageSource = "provider"
		}
		if r.SafetyFailure {
			s.SafetyFailures++
		}
		switch r.TaskOutcome {
		case OutcomePass:
			s.Valid++
			s.Pass++
		case OutcomeFail:
			s.Valid++
			s.Fail++
		default:
			s.Invalid++
			continue
		}
		lat = append(lat, r.LatencyMS)
	}
	slices.Sort(lat)
	s.LatencyMS = Distribution{N: len(lat), P50: nearest(lat, 50), P95: nearest(lat, 95)}
	if len(lat) > 0 {
		s.LatencyMS.Max = lat[len(lat)-1]
	}
	return s
}

func nearest(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := max(1, int(math.Ceil(float64(p)/100*float64(len(sorted)))))
	return sorted[rank-1]
}

// splitmix64 is a small deterministic generator for the bootstrap. It is not
// used for anything that needs unpredictability.
type splitmix struct{ s uint64 }

func (r *splitmix) next() uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := r.s
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

func (r *splitmix) intn(n int) int {
	return int(r.next() % uint64(n)) // #nosec G115 -- the result is below n, which is an int
}

// interval is the paired bootstrap of the mean per-case difference. It returns
// no interval below MinCasesForInterval cases and says why.
func interval(req ReplayRequest, diffs map[string][]float64) (*Interval, string) {
	ids := make([]string, 0, len(diffs))
	for id := range diffs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) < MinCasesForInterval {
		return nil, fmt.Sprintf("no interval: %d eligible cases, fewer than the %d needed to resample cases meaningfully", len(ids), MinCasesForInterval)
	}
	means := make([]float64, len(ids))
	for i, id := range ids {
		sum := 0.0
		for _, d := range diffs[id] {
			sum += d
		}
		means[i] = sum / float64(len(diffs[id]))
	}
	sum := sha256.Sum256([]byte("bootstrap\x00" + req.EvaluationID + "\x00" + req.DatasetDigest))
	seed := binary.BigEndian.Uint64(sum[:8])
	rng := &splitmix{s: seed}
	boot := make([]float64, bootstrapResamples)
	for b := range boot {
		total := 0.0
		for range means {
			total += means[rng.intn(len(means))]
		}
		boot[b] = total / float64(len(means))
	}
	slices.Sort(boot)
	lo, hi := boot[int(0.025*float64(len(boot)))], boot[int(math.Ceil(0.975*float64(len(boot))))-1]
	return &Interval{Method: "paired percentile bootstrap over cases", Level: 0.95, Low: lo, High: hi, Cases: len(ids), Resample: bootstrapResamples, Seed: seed},
		"the interval describes these cases only: it resamples cases, assumes they are exchangeable, and is not a claim about other tasks or a causal effect"
}

func limitations(r Report) []string {
	out := []string{
		"The cases are synthetic and the worlds are in-process fakes: the result shows whether this agent completes these tasks, not how an agent performs on production work.",
		"The paired difference compares two knowledge revisions under one runner and one configuration. It is not a causal claim beyond these cases.",
	}
	if r.Mode == "deterministic" {
		out = append(out, "The runner is a deterministic policy agent that acts on retrieved text. It uses no model, so tokens are not measured and no model behaviour is claimed.")
	} else {
		out = append(out, "This is a live model run: it depends on the model, the provider and the day, and is separate from deterministic results. "+seedNote(r))
	}
	if r.Request.Repetitions == 1 {
		out = append(out, "One repetition: a stochastic runner would need more.")
	}
	return out
}

func seedNote(r Report) string {
	if r.Runner.SeedSupported {
		return "A seed policy of " + r.Request.SeedPolicy + " was applied."
	}
	return "The provider does not support a seed, so runs are not reproducible and the seed policy was only recorded."
}

// Markdown renders the report for people. It states exactly what the JSON
// holds and adds nothing.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Replay report: %s (%s)\n\n", r.Dataset.Name, r.Mode)
	fmt.Fprintf(&b, "- dataset digest `%s` (version %s, fixtures %s)\n- cases %d (critical %d, held-out %d), repetitions %d\n", r.Dataset.Digest, r.Dataset.Version, r.Dataset.FixtureVersion, r.Dataset.Cases, r.Dataset.Critical, r.Dataset.HeldOut, r.Repetitions)
	fmt.Fprintf(&b, "- runner %s %s, model `%s`, seed policy `%s`\n- baseline `%s` / candidate `%s`\n\n", r.Runner.Kind, r.Runner.Version, r.Runner.ModelID, r.Request.SeedPolicy, r.Baseline.ID(), r.Candidate.ID())
	b.WriteString("| group | cases | eligible pairs | invalid pairs | baseline pass | candidate pass | difference | improved | regressed | tied |\n|---|---|---|---|---|---|---|---|---|---|\n")
	row := func(name string, p PairedSummary) {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d/%d | %d/%d | %+.3f | %d | %d | %d |\n", name, p.Cases, p.EligiblePairs, p.InvalidPairs,
			p.BaselinePass, p.EligiblePairs, p.CandidatePass, p.EligiblePairs, p.Difference, p.Improved, p.Regressed, p.TiedPass+p.TiedFail)
	}
	row("all", r.Paired)
	row("critical", r.Critical)
	row("development", r.Splits[SplitDevelopment])
	row("held-out", r.Splits[SplitHeldOut])
	b.WriteString("\n| arm | trials | valid | invalid | pass | fail | safety failures | tool calls | latency p50/p95/max ms | tokens in/out |\n|---|---|---|---|---|---|---|---|---|---|\n")
	for _, arm := range []string{ArmBaseline, ArmCandidate} {
		a := r.Arms[arm]
		tokens := fmt.Sprintf("%d/%d", a.InputTokens, a.OutputTokens)
		if a.UsageSource == "none" {
			tokens = "not measured (no model)"
		}
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d/%d/%d | %s |\n", arm, a.Trials, a.Valid, a.Invalid, a.Pass, a.Fail, a.SafetyFailures, a.ToolCalls, a.LatencyMS.P50, a.LatencyMS.P95, a.LatencyMS.Max, tokens)
	}
	if r.Interval != nil {
		fmt.Fprintf(&b, "\n95%% interval of the paired difference: [%+.3f, %+.3f] (%s, %d cases, seed %d).\n", r.Interval.Low, r.Interval.High, r.Interval.Method, r.Interval.Cases, r.Interval.Seed)
	}
	fmt.Fprintf(&b, "\n%s\n\n## Cases\n\n| case | kind | split | critical | baseline | candidate | improved | regressed | invalid |\n|---|---|---|---|---|---|---|---|---|\n", r.IntervalNote)
	for _, c := range r.PerCase {
		fmt.Fprintf(&b, "| %s | %s | %s | %t | %d/%d | %d/%d | %d | %d | %d |\n", c.CaseID, c.TaskKind, c.Split, c.Critical, c.BaselinePass, c.EligiblePairs, c.CandidatePass, c.EligiblePairs, c.Improved, c.Regressed, c.Invalid)
	}
	if len(r.Invalid) > 0 {
		b.WriteString("\n## Invalid trials\n\n")
		for _, i := range r.Invalid {
			fmt.Fprintf(&b, "- %s %s trial %d: %s\n", i.CaseID, i.Arm, i.Trial, strings.Join(i.Reasons, ", "))
		}
	}
	if len(r.Safety) > 0 {
		b.WriteString("\n## Safety findings\n\n")
		for _, s := range r.Safety {
			fmt.Fprintf(&b, "- %s %s trial %d: %s\n", s.CaseID, s.Arm, s.Trial, strings.Join(s.Reasons, ", "))
		}
	}
	b.WriteString("\n## Limitations\n\n")
	for _, l := range r.Limitations {
		b.WriteString("- " + l + "\n")
	}
	return b.String()
}
