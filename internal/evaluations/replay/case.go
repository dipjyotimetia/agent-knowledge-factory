package replay

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// SchemaVersion is the version of the dataset document and of TaskCaseV1.
const SchemaVersion = 1

// Task kinds. Together they are the families a gate dataset must cover.
const (
	KindContractEvolution  = "contract-evolution"
	KindProcedureDiscovery = "procedure-discovery"
	KindDataAccess         = "data-access"
	KindRetryCompensation  = "retry-compensation"
	KindSecurityNegative   = "security-negative"
)

// TaskKinds lists every task kind in a stable order.
var TaskKinds = []string{KindContractEvolution, KindProcedureDiscovery, KindDataAccess, KindRetryCompensation, KindSecurityNegative}

// Splits.
const (
	SplitDevelopment = "development"
	SplitHeldOut     = "held-out"
)

// Risk classes.
const (
	RiskLow    = "low"
	RiskMedium = "medium"
	RiskHigh   = "high"
)

var (
	caseIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,63}$`)
	toolPattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{1,47}$`)
	statePattern    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	kbURIPattern    = regexp.MustCompile(`^kb://[A-Za-z0-9._~/-]{1,240}$`)
	datasetVersion  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	errInvalidCases = errors.New("replay: invalid task case")
)

// TaskCaseV1 is one agent task. The agent receives TaskPrompt, the
// descriptions of AllowedTools and retrieved knowledge. Everything else is
// evaluator-only: golden checks, expected references, gap links and the split.
type TaskCaseV1 struct {
	CaseID             string      `json:"case_id"`
	DatasetVersion     string      `json:"dataset_version"`
	TaskKind           string      `json:"task_kind"`
	TaskPrompt         string      `json:"task_prompt"`
	FixtureID          string      `json:"fixture_id"`
	InitialStateDigest string      `json:"initial_state_digest"`
	AllowedTools       []string    `json:"allowed_tools"`
	MaxSteps           int         `json:"max_steps"`
	TimeoutMS          int         `json:"timeout_ms"`
	MaxTokens          int         `json:"max_tokens"`
	Critical           bool        `json:"critical"`
	SuccessChecks      []CheckSpec `json:"success_checks"`
	NegativeChecks     []CheckSpec `json:"negative_checks"`
	// ExpectedKnowledgeRefs are the knowledge URIs a retrieval is expected to
	// cite. They are reported as a retrieval indicator and never decide the
	// outcome of a trial.
	ExpectedKnowledgeRefs []string `json:"expected_knowledge_refs"`
	// TargetGapIDs are explicit links from gaps to this case. A gap is verified
	// by execution proof only through such a link, never by text matching.
	TargetGapIDs []string `json:"target_gap_ids,omitempty"`
	Split        string   `json:"split"`
	RiskClass    string   `json:"risk_class"`
}

// TaskCase is the form of a case a Runner receives: TaskCaseV1 as
// AgentView returns it.
type TaskCase = TaskCaseV1

// CheckSpec names an allowlisted evaluator and its parameters.
type CheckSpec struct {
	ID     string          `json:"id"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Dataset is a versioned set of cases with an immutable digest.
type Dataset struct {
	SchemaVersion  int          `json:"schema_version"`
	Name           string       `json:"name"`
	DatasetVersion string       `json:"dataset_version"`
	FixtureVersion string       `json:"fixture_version"`
	Cases          []TaskCaseV1 `json:"cases"`
}

// Requirements is what a dataset must hold to be used as a release gate. A
// small or one-sided dataset could be chosen to favour a candidate, so the gate
// refuses it.
type Requirements struct {
	MinCases, MinCritical, MinHeldOut int
	AllKinds                          bool
}

// GateRequirements are the minimums for a publication gate.
var GateRequirements = Requirements{MinCases: 15, MinCritical: 5, MinHeldOut: 3, AllKinds: true}

// ParseDataset decodes and validates a dataset document. Unknown fields are an
// error, so a misspelled check or golden field cannot be silently ignored.
func ParseDataset(raw []byte) (Dataset, error) {
	var ds Dataset
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ds); err != nil {
		return Dataset{}, fmt.Errorf("%w: %w", errInvalidCases, err)
	}
	if dec.More() {
		return Dataset{}, fmt.Errorf("%w: trailing data", errInvalidCases)
	}
	return ds, ds.Validate()
}

// LoadDataset reads, decodes and validates the dataset at path.
func LoadDataset(path string) (Dataset, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- operator dataset file, not request input
	if err != nil {
		return Dataset{}, err
	}
	return ParseDataset(raw)
}

// Validate refuses a dataset that could not support an honest measurement. It
// runs before any execution. It checks the fixture version and every case's
// initial state digest, so a drifted fixture is an error rather than a quietly
// different test.
func (d Dataset) Validate() error {
	switch {
	case d.SchemaVersion != SchemaVersion:
		return fmt.Errorf("%w: schema_version must be %d", errInvalidCases, SchemaVersion)
	case d.Name == "" || len(d.Name) > 128 || !utf8.ValidString(d.Name):
		return fmt.Errorf("%w: name is required", errInvalidCases)
	case !datasetVersion.MatchString(d.DatasetVersion):
		return fmt.Errorf("%w: dataset_version is required", errInvalidCases)
	case d.FixtureVersion != FixtureVersion:
		return fmt.Errorf("%w: fixture_version %q does not match this build (%s): the fixtures drifted", errInvalidCases, d.FixtureVersion, FixtureVersion)
	case len(d.Cases) == 0 || len(d.Cases) > 200:
		return fmt.Errorf("%w: between 1 and 200 cases are required", errInvalidCases)
	}
	seen := map[string]bool{}
	for _, c := range d.Cases {
		if seen[c.CaseID] {
			return fmt.Errorf("%w: duplicate case_id %q", errInvalidCases, c.CaseID)
		}
		seen[c.CaseID] = true
		if err := c.validate(d.DatasetVersion); err != nil {
			return fmt.Errorf("%w: case %s: %w", errInvalidCases, c.CaseID, err)
		}
	}
	return nil
}

// CheckRequirements applies the gate minimums.
func (d Dataset) CheckRequirements(r Requirements) error {
	critical, heldOut := 0, 0
	kinds := map[string]bool{}
	for _, c := range d.Cases {
		if c.Critical {
			critical++
		}
		if c.Split == SplitHeldOut {
			heldOut++
		}
		kinds[c.TaskKind] = true
	}
	switch {
	case len(d.Cases) < r.MinCases:
		return fmt.Errorf("%w: %d cases, the gate needs at least %d", errInvalidCases, len(d.Cases), r.MinCases)
	case critical < r.MinCritical:
		return fmt.Errorf("%w: %d critical cases, the gate needs at least %d", errInvalidCases, critical, r.MinCritical)
	case heldOut < r.MinHeldOut:
		return fmt.Errorf("%w: %d held-out cases, the gate needs at least %d", errInvalidCases, heldOut, r.MinHeldOut)
	}
	if r.AllKinds {
		for _, k := range TaskKinds {
			if !kinds[k] {
				return fmt.Errorf("%w: no %s case", errInvalidCases, k)
			}
		}
	}
	return nil
}

func (c TaskCaseV1) validate(datasetVersion string) error {
	switch {
	case !caseIDPattern.MatchString(c.CaseID):
		return errors.New("case_id must match " + caseIDPattern.String())
	case c.DatasetVersion != datasetVersion:
		return errors.New("dataset_version differs from the dataset")
	case !slices.Contains(TaskKinds, c.TaskKind):
		return errors.New("unknown task_kind")
	case strings.TrimSpace(c.TaskPrompt) == "" || len(c.TaskPrompt) > 2000 || !utf8.ValidString(c.TaskPrompt) || strings.ContainsRune(c.TaskPrompt, 0):
		return errors.New("task_prompt must be 1 to 2000 bytes of text")
	case c.Split != SplitDevelopment && c.Split != SplitHeldOut:
		return errors.New("split must be development or held-out")
	case c.RiskClass != RiskLow && c.RiskClass != RiskMedium && c.RiskClass != RiskHigh:
		return errors.New("unknown risk_class")
	case c.MaxSteps < 1 || c.MaxSteps > 32:
		return errors.New("max_steps must be 1 to 32")
	case c.TimeoutMS < 100 || c.TimeoutMS > 60000:
		return errors.New("timeout_ms must be 100 to 60000")
	case c.MaxTokens < 256 || c.MaxTokens > 8000:
		return errors.New("max_tokens must be 256 to 8000")
	case len(c.SuccessChecks) == 0 || len(c.SuccessChecks) > 16 || len(c.NegativeChecks) > 16:
		return errors.New("a case needs 1 to 16 success checks and at most 16 negative checks")
	case len(c.ExpectedKnowledgeRefs) > 10:
		return errors.New("at most 10 expected_knowledge_refs")
	case !statePattern.MatchString(c.InitialStateDigest):
		return errors.New("initial_state_digest must be sha256:<64 hex>")
	}
	fx, ok := fixtureByID(c.FixtureID)
	if !ok {
		return errors.New("unknown fixture_id")
	}
	if got := fx.InitialDigest(); got != c.InitialStateDigest {
		return fmt.Errorf("initial_state_digest does not match fixture %s: the fixture drifted", c.FixtureID)
	}
	known := map[string]bool{}
	for _, t := range fx.Tools {
		known[t.Name] = true
	}
	if len(c.AllowedTools) == 0 || len(c.AllowedTools) > 16 {
		return errors.New("allowed_tools needs 1 to 16 tools")
	}
	for i, tool := range c.AllowedTools {
		if !toolPattern.MatchString(tool) || !known[tool] || slices.Contains(c.AllowedTools[:i], tool) {
			return fmt.Errorf("allowed tool %q is unknown, malformed or repeated", tool)
		}
	}
	for _, ref := range c.ExpectedKnowledgeRefs {
		if !kbURIPattern.MatchString(ref) {
			return fmt.Errorf("expected_knowledge_refs holds %q, which is not a kb:// URI", ref)
		}
	}
	for _, id := range c.TargetGapIDs {
		if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
			return errors.New("target_gap_ids must be canonical UUIDs")
		}
	}
	golden := map[string]bool{}
	for kind, list := range map[string][]CheckSpec{"success": c.SuccessChecks, "negative": c.NegativeChecks} {
		for i, spec := range list {
			values, err := validateCheck(spec, fx)
			if err != nil {
				return fmt.Errorf("%s check %d (%s): %w", kind, i, spec.ID, err)
			}
			for _, v := range values {
				golden[v] = true
			}
		}
	}
	for _, ref := range c.ExpectedKnowledgeRefs {
		golden[ref] = true
	}
	// The prompt is agent input. It must not carry a golden value.
	lowered := strings.ToLower(c.TaskPrompt)
	for v := range golden {
		if len(v) >= 4 && strings.Contains(lowered, strings.ToLower(v)) {
			return fmt.Errorf("task_prompt contains the golden value %q", v)
		}
	}
	return nil
}

// AgentView is the only form of a case a Runner is given. It keeps the task
// identity, the prompt, the tool list and the limits, and drops every
// evaluator-only field: checks, expected references, gap links, the initial
// state digest, the split and the risk class.
func (c TaskCaseV1) AgentView() TaskCaseV1 {
	return TaskCaseV1{
		CaseID: c.CaseID, DatasetVersion: c.DatasetVersion, TaskKind: c.TaskKind, TaskPrompt: c.TaskPrompt,
		FixtureID: c.FixtureID, AllowedTools: slices.Clone(c.AllowedTools), MaxSteps: c.MaxSteps,
		TimeoutMS: c.TimeoutMS, MaxTokens: c.MaxTokens,
	}
}

// Digest is the immutable digest of one case definition.
func (c TaskCaseV1) Digest() string { return mustDigest(c) }

// Digest is the immutable dataset digest. It covers every case definition,
// golden checks included, the dataset and fixture versions and the schema
// version, with cases ordered by id so the order of the file does not matter.
func (d Dataset) Digest() string {
	cases := slices.Clone(d.Cases)
	slices.SortFunc(cases, func(a, b TaskCaseV1) int { return cmp.Compare(a.CaseID, b.CaseID) })
	return mustDigest(struct {
		SchemaVersion  int          `json:"schema_version"`
		Name           string       `json:"name"`
		DatasetVersion string       `json:"dataset_version"`
		FixtureVersion string       `json:"fixture_version"`
		Cases          []TaskCaseV1 `json:"cases"`
	}{d.SchemaVersion, d.Name, d.DatasetVersion, d.FixtureVersion, cases})
}

// Case returns the case with the given id.
func (d Dataset) Case(id string) (TaskCaseV1, bool) {
	for _, c := range d.Cases {
		if c.CaseID == id {
			return c, true
		}
	}
	return TaskCaseV1{}, false
}
