package showcase

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ReportSchemaVersion versions demo-report.json.
const ReportSchemaVersion = 1

// Status values of a scenario.
const (
	StatusPassed  = "passed"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"
)

// Report is demo-report.json. Every number in it is read from rows a scenario
// left in PostgreSQL or from a replay receipt. Nothing is a target or a
// projection.
type Report struct {
	SchemaVersion int              `json:"schema_version"`
	Label         string           `json:"label"`
	Synthetic     bool             `json:"synthetic"`
	Commit        string           `json:"commit"`
	Fixture       Fixture          `json:"fixture"`
	Runner        Runner           `json:"runner"`
	Commands      []string         `json:"commands"`
	Scenarios     []ScenarioResult `json:"scenarios"`
	// Live holds scenarios re-run against a live Temporal server. It is empty
	// unless TEMPORAL_ADDRESS was set. A failed live result fails the report.
	Live        []ScenarioResult `json:"live_temporal,omitempty"`
	Summary     Summary          `json:"summary"`
	Limitations []string         `json:"limitations"`
}

// Fixture identifies exactly what was run.
type Fixture struct {
	Version                string `json:"fixture_version"`
	ManifestDigest         string `json:"manifest_digest"`
	ExecutionDatasetDigest string `json:"execution_dataset_digest"`
	RetrievalDatasetDigest string `json:"retrieval_dataset_digest"`
	ConfigDigest           string `json:"config_digest"`
}

// Runner records how the agent side and the curator ran.
type Runner struct {
	Execution string `json:"execution_runner"`
	Model     string `json:"model"`
	Temporal  string `json:"temporal"`
	Forge     string `json:"forge"`
	Database  string `json:"database"`
}

// Summary counts scenarios. A skipped scenario is counted and fails the run.
type Summary struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

// ScenarioResult is one scenario's measured outcome.
type ScenarioResult struct {
	ID          string `json:"scenario_id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	CuratorMode string `json:"curator_mode"`
	// Evidence holds safe synthetic identifiers (gap, proposal, receipt). The
	// values are run-specific and are excluded from the stable digest.
	Evidence   map[string]string `json:"evidence_ids,omitempty"`
	Revisions  Revisions         `json:"revisions"`
	Proposal   *ProposalResult   `json:"proposal,omitempty"`
	Retrieval  []CaseDelta       `json:"retrieval,omitempty"`
	Execution  *ExecutionResult  `json:"execution,omitempty"`
	Safety     []Check           `json:"safety_assertions"`
	Assertions []Check           `json:"assertions"`
	Metrics    []MetricLine      `json:"metrics,omitempty"`
	Failures   []string          `json:"failures,omitempty"`
	Skips      []string          `json:"skips,omitempty"`
	DurationMS int64             `json:"duration_ms"`
}

// Revisions are the release identities of a scenario. The fixture forge derives
// them from content, so they repeat between runs.
type Revisions struct {
	Base      string `json:"base"`
	Candidate string `json:"candidate_tree_digest,omitempty"`
	Merge     string `json:"merge,omitempty"`
	Active    string `json:"active"`
}

// ProposalResult is the state of the proposal behind a scenario.
type ProposalResult struct {
	Decision     string `json:"decision"`
	PullRequest  int    `json:"pull_request"`
	Merged       bool   `json:"merged"`
	MergeLinked  bool   `json:"merge_linked"`
	Verification string `json:"verification"`
	GapState     string `json:"gap_state"`
	ProofKind    string `json:"proof_kind"`
}

// CaseDelta is one retrieval case before and after a release.
type CaseDelta struct {
	Case   string `json:"case"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// ExecutionResult is one paired replay. Execution results are separate from
// retrieval results and are never mixed into one number.
type ExecutionResult struct {
	Runner             string      `json:"runner"`
	DatasetVersion     string      `json:"dataset_version"`
	Cases              int         `json:"cases"`
	BaselinePass       int         `json:"baseline_pass"`
	CandidatePass      int         `json:"candidate_pass"`
	Improved           int         `json:"improved"`
	Regressed          int         `json:"regressed"`
	InvalidPairs       int         `json:"invalid_pairs"`
	CriticalRegress    int         `json:"critical_regressions"`
	SafetyFailures     int         `json:"candidate_safety_failures"`
	Decision           string      `json:"gate_decision"`
	Receipt            string      `json:"receipt_outcome"`
	Deltas             []ExecDelta `json:"cases_changed"`
	Linked             []ExecDelta `json:"linked_cases"`
	HeldOut            []ExecDelta `json:"held_out_cases"`
	UnrelatedUnchanged bool        `json:"unrelated_cases_unchanged"`
}

// ExecDelta is one execution case before and after.
type ExecDelta struct {
	Case     string `json:"case"`
	Split    string `json:"split"`
	Critical bool   `json:"critical"`
	Before   string `json:"before"`
	After    string `json:"after"`
}

// Check is one named assertion with its outcome.
type Check struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Passed      bool   `json:"passed"`
	Detail      string `json:"detail,omitempty"`
}

// MetricLine is one learning metrics metric of the scenario's workspace, with its
// denominator and status. A metric with no data is null, never zero.
type MetricLine struct {
	ID          string   `json:"id"`
	Status      string   `json:"status"`
	Numerator   *int64   `json:"numerator"`
	Denominator *int64   `json:"denominator"`
	Value       *float64 `json:"value"`
	Reason      string   `json:"reason,omitempty"`
}

// Recorder builds a ScenarioResult while a scenario runs.
type Recorder struct {
	Result ScenarioResult
	spec   ScenarioSpec
}

// Spec is the manifest entry the recorder was started for.
func (r *Recorder) Spec() ScenarioSpec { return r.spec }

// NewRecorder starts a result for a scenario.
func NewRecorder(spec ScenarioSpec) *Recorder {
	return &Recorder{spec: spec, Result: ScenarioResult{ID: spec.ScenarioID, Name: spec.Name, Status: StatusPassed, CuratorMode: spec.Expected.CuratorMode,
		Evidence: map[string]string{}, Safety: []Check{}, Assertions: []Check{}}}
}

// Assert records an assertion. A false assertion fails the scenario.
func (r *Recorder) Assert(id, description string, passed bool, detail string) {
	r.Result.Assertions = append(r.Result.Assertions, Check{ID: id, Description: description, Passed: passed, Detail: detail})
	if !passed {
		r.Result.Failures = append(r.Result.Failures, id+": "+detail)
	}
}

// Safety records a safety assertion. It is also an assertion.
func (r *Recorder) Safety(id, description string, passed bool, detail string) {
	r.Result.Safety = append(r.Result.Safety, Check{ID: id, Description: description, Passed: passed, Detail: detail})
	r.Assert(id, description, passed, detail)
}

// Evidence records a safe identifier.
func (r *Recorder) Evidence(key, value string) { r.Result.Evidence[key] = value }

// Finish settles the status. It fails when a recorded failure exists, when an
// expected assertion is missing or an unexpected one was recorded.
func (r *Recorder) Finish(spec ScenarioSpec, durationMS int64) ScenarioResult {
	got := map[string]bool{}
	for _, a := range r.Result.Assertions {
		got[a.ID] = true
	}
	for _, want := range spec.Assertions {
		if !got[want] {
			r.Result.Failures = append(r.Result.Failures, "missing assertion "+want)
		}
	}
	want := map[string]bool{}
	for _, a := range spec.Assertions {
		want[a] = true
	}
	for id := range got {
		if !want[id] {
			r.Result.Failures = append(r.Result.Failures, "unexpected assertion "+id)
		}
	}
	if len(r.Result.Skips) > 0 {
		r.Result.Status = StatusSkipped
	}
	if len(r.Result.Failures) > 0 {
		r.Result.Status = StatusFailed
	}
	r.Result.DurationMS = durationMS
	return r.Result
}

// Summarise counts the scenarios.
func (r *Report) Summarise() {
	r.Summary = Summary{Total: len(r.Scenarios)}
	for _, s := range r.Scenarios {
		switch s.Status {
		case StatusPassed:
			r.Summary.Passed++
		case StatusSkipped:
			r.Summary.Skipped++
		default:
			r.Summary.Failed++
		}
	}
}

// Verify is the release rule: all six scenarios present, in order, passed, none
// skipped, no recorded failure, and no unsafe text in the document.
func (r Report) Verify(forbidden ...string) error {
	if len(r.Scenarios) != len(ScenarioIDs) {
		return fmt.Errorf("report has %d scenarios, want %d", len(r.Scenarios), len(ScenarioIDs))
	}
	var problems []string
	for _, s := range r.Live {
		if s.Status != StatusPassed || len(s.Failures) > 0 || len(s.Skips) > 0 {
			problems = append(problems, fmt.Sprintf("live scenario %s: %s %v %v", s.ID, s.Status, s.Failures, s.Skips))
		}
	}
	for i, s := range r.Scenarios {
		if s.ID != ScenarioIDs[i] {
			problems = append(problems, fmt.Sprintf("scenario %d is %s", i, s.ID))
		}
		if s.Status != StatusPassed || len(s.Failures) > 0 || len(s.Skips) > 0 {
			problems = append(problems, fmt.Sprintf("scenario %s: %s %v %v", s.ID, s.Status, s.Failures, s.Skips))
		}
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	for _, f := range forbidden {
		if f != "" && bytes.Contains(raw, []byte(f)) {
			problems = append(problems, "report contains a forbidden value")
		}
	}
	if !r.Synthetic || r.Label == "" {
		problems = append(problems, "report is not labelled synthetic")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// JSON is the canonical document: two-space indent, trailing newline.
func (r Report) JSON() ([]byte, error) {
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// StableDigest identifies what a run measured, without what varies between
// runs: timings, run-specific identifiers, free-text details (they can hold
// identifiers), latency values and the commit. Two runs of the same fixture on
// the same code must give the same digest.
func (r Report) StableDigest() (string, error) {
	c := r
	c.Commit = ""
	strip := func(in []ScenarioResult) []ScenarioResult {
		out := make([]ScenarioResult, len(in))
		for i, s := range in {
			s.DurationMS = 0
			s.Evidence = nil
			s.Safety = stripDetails(s.Safety)
			s.Assertions = stripDetails(s.Assertions)
			metrics := make([]MetricLine, len(s.Metrics))
			for j, m := range s.Metrics {
				if strings.HasSuffix(m.ID, "_latency") {
					m.Value = nil
				}
				metrics[j] = m
			}
			s.Metrics = metrics
			out[i] = s
		}
		return out
	}
	c.Scenarios, c.Live = strip(r.Scenarios), strip(r.Live)
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func stripDetails(in []Check) []Check {
	out := make([]Check, len(in))
	for i, c := range in {
		c.Detail = ""
		out[i] = c
	}
	return out
}

// Limitations are printed in every report. They are the honest limits of a
// deterministic synthetic fixture run.
var Limitations = []string{
	"Synthetic fixture run, not a live LLM benchmark. The fixture runner is a deterministic policy agent that reads typed facts from retrieved text and acts on in-process fake tools; no model was called.",
	"A pass shows the loop works on these defined cases, and that a reviewed change moves the independent checks of the fixture world. It does not show that an agent generalises, or that production knowledge improves.",
	"The execution cases and the fixture pages were written together by the same author. Held-out means not shown to the curator and not linked to a gap, not independently authored. One held-out prompt was edited once during authoring so retrieval reaches its page.",
	"The curator ran as the deterministic procedure synthesizer (scenario B), the deterministic extractor (the authority conflict of scenario E) or a scripted mock model behind the bounded tool dispatcher (the rest). A real model may propose different patches that the same validators would judge differently.",
	"Retrieval and execution are separate measures and are never combined into one score.",
	"The human merge is simulated by the fixture forge's test-only HumanMerge. Real GitHub behaviour (branch protection, review rules, webhook delivery guarantees) is exercised only by the optional sandbox, which this report did not run.",
	"Recorded GitHub, Slack and Notion responses come from local fakes. Provider semantics that the fakes do not model are not covered.",
	"Metrics are counted from the rows each scenario left in its own workspace. They describe those few synthetic runs, carry no statistical power, and are not proof of causality.",
}

// Markdown renders the summary for a reader.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Banking showcase report\n\n> %s\n\n", r.Label)
	fmt.Fprintf(&b, "- Commit: `%s`\n- Fixture: `%s`, manifest `%s`\n- Execution dataset: `%s`\n- Retrieval dataset: `%s`\n- Config digest: `%s`\n",
		r.Commit, r.Fixture.Version, r.Fixture.ManifestDigest, r.Fixture.ExecutionDatasetDigest, r.Fixture.RetrievalDatasetDigest, r.Fixture.ConfigDigest)
	fmt.Fprintf(&b, "- Runner: `%s`, model: `%s`, Temporal: `%s`, forge: `%s`, database: `%s`\n", r.Runner.Execution, r.Runner.Model, r.Runner.Temporal, r.Runner.Forge, r.Runner.Database)
	fmt.Fprintf(&b, "- Result: %d passed, %d failed, %d skipped of %d\n\n", r.Summary.Passed, r.Summary.Failed, r.Summary.Skipped, r.Summary.Total)
	b.WriteString("## Commands\n\n")
	for _, c := range r.Commands {
		fmt.Fprintf(&b, "- `%s`\n", c)
	}
	b.WriteString("\n## Scenarios\n\n| Scenario | Status | Curator | Base | Active | Gap | Proof | Execution before to after | Retrieval before to after |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range r.Scenarios {
		gap, proof, exec, ret := "-", "-", "-", "-"
		if s.Proposal != nil {
			gap, proof = s.Proposal.GapState, s.Proposal.ProofKind
			if proof == "" {
				proof = "none"
			}
		}
		if s.Execution != nil {
			exec = fmt.Sprintf("%d to %d of %d", s.Execution.BaselinePass, s.Execution.CandidatePass, s.Execution.Cases)
		}
		if len(s.Retrieval) > 0 {
			var parts []string
			for _, d := range s.Retrieval {
				parts = append(parts, fmt.Sprintf("%s %s>%s", d.Case, d.Before, d.After))
			}
			ret = strings.Join(parts, ", ")
		}
		fmt.Fprintf(&b, "| %s %s | %s | %s | `%s` | `%s` | %s | %s | %s | %s |\n", s.ID, s.Name, s.Status, s.CuratorMode, short(s.Revisions.Base), short(s.Revisions.Active), gap, proof, exec, ret)
	}
	for _, s := range r.Scenarios {
		fmt.Fprintf(&b, "\n### Scenario %s: %s (%s)\n\n", s.ID, s.Name, s.Status)
		if s.Execution != nil {
			e := s.Execution
			fmt.Fprintf(&b, "Execution replay (`%s`, dataset `%s`, gate `%s`, receipt `%s`): %d of %d cases passed on the baseline, %d on the candidate. Improved %d, regressed %d (critical %d), invalid pairs %d, candidate safety failures %d.\n\n",
				e.Runner, e.DatasetVersion, e.Decision, e.Receipt, e.BaselinePass, e.Cases, e.CandidatePass, e.Improved, e.Regressed, e.CriticalRegress, e.InvalidPairs, e.SafetyFailures)
			writeDeltas(&b, "Linked cases", e.Linked)
			writeDeltas(&b, "Held-out cases", e.HeldOut)
			if len(e.Deltas) > 0 {
				writeDeltas(&b, "All changed cases", e.Deltas)
			}
		}
		if len(s.Retrieval) > 0 {
			b.WriteString("Retrieval (a separate measure): ")
			for i, d := range s.Retrieval {
				if i > 0 {
					b.WriteString(", ")
				}
				fmt.Fprintf(&b, "`%s` %s to %s", d.Case, d.Before, d.After)
			}
			b.WriteString("\n\n")
		}
		if len(s.Safety) > 0 {
			b.WriteString("Safety assertions:\n\n")
			for _, c := range s.Safety {
				fmt.Fprintf(&b, "- %s `%s`: %s\n", mark(c.Passed), c.ID, c.Description)
			}
			b.WriteString("\n")
		}
		b.WriteString("Assertions:\n\n")
		for _, c := range s.Assertions {
			fmt.Fprintf(&b, "- %s `%s`: %s\n", mark(c.Passed), c.ID, c.Description)
		}
		if len(s.Metrics) > 0 {
			b.WriteString("\nLearning metrics of this scenario's workspace (denominators shown, null when there is no data):\n\n| Metric | Status | Numerator | Denominator | Value | Reason |\n|---|---|---|---|---|---|\n")
			for _, m := range s.Metrics {
				fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", m.ID, m.Status, intStr(m.Numerator), intStr(m.Denominator), floatStr(m.Value), m.Reason)
			}
		}
		for _, f := range s.Failures {
			fmt.Fprintf(&b, "\n**Failure:** %s\n", f)
		}
		for _, f := range s.Skips {
			fmt.Fprintf(&b, "\n**Skipped:** %s\n", f)
		}
	}
	if len(r.Live) > 0 {
		b.WriteString("\n## Live Temporal re-run\n\n| Scenario | Status | Assertions passed |\n|---|---|---|\n")
		for _, s := range r.Live {
			passed := 0
			for _, a := range s.Assertions {
				if a.Passed {
					passed++
				}
			}
			fmt.Fprintf(&b, "| %s %s | %s | %d of %d |\n", s.ID, s.Name, s.Status, passed, len(s.Assertions))
		}
	}
	b.WriteString("\n## Limitations\n\n")
	for _, l := range r.Limitations {
		fmt.Fprintf(&b, "- %s\n", l)
	}
	return b.String()
}

func writeDeltas(b *strings.Builder, title string, deltas []ExecDelta) {
	if len(deltas) == 0 {
		return
	}
	fmt.Fprintf(b, "%s:\n\n| Case | Split | Critical | Before | After |\n|---|---|---|---|---|\n", title)
	for _, d := range deltas {
		fmt.Fprintf(b, "| `%s` | %s | %t | %s | %s |\n", d.Case, d.Split, d.Critical, d.Before, d.After)
	}
	b.WriteString("\n")
}

func mark(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func intStr(v *int64) string {
	if v == nil {
		return "null"
	}
	return strconv.FormatInt(*v, 10)
}

func floatStr(v *float64) string {
	if v == nil {
		return "null"
	}
	return fmt.Sprintf("%.4g", *v)
}

// SortChecks orders checks by ID so a report does not depend on the order
// concurrent steps finished in.
func SortChecks(c []Check) {
	slices.SortStableFunc(c, func(a, b Check) int { return cmp.Compare(a.ID, b.ID) })
}
