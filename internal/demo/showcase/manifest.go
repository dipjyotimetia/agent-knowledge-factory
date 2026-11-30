package showcase

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// FixtureVersion identifies the showcase fixture set. A change to any fixture
// file of the showcase changes the manifest digest, not this label.
const FixtureVersion = "banking-showcase-v1"

// Label is printed on every report. The showcase is a deterministic fixture
// run: it proves the factory's loop works on defined cases and says nothing
// about a live model.
const Label = "Synthetic fixture run, not a live LLM benchmark. A pass shows the loop and the fixture checks work on these cases, not that an agent generalises."

// ScenarioIDs are the six scenarios of the showcase, in report order.
var ScenarioIDs = []string{"A", "B", "C", "D", "E", "F"}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`)

// Manifest is the deterministic scenario manifest.
type Manifest struct {
	SchemaVersion  int            `json:"schema_version"`
	FixtureVersion string         `json:"fixture_version"`
	Synthetic      bool           `json:"synthetic"`
	Description    string         `json:"description"`
	Scenarios      []ScenarioSpec `json:"scenarios"`
}

// ScenarioSpec is one scenario: its initial state, the signals that start it,
// the decision it must reach, the reviewer action it simulates, the task cases
// that judge it and the assertion IDs it must record.
type ScenarioSpec struct {
	ScenarioID      string            `json:"scenario_id"`
	Name            string            `json:"name"`
	FixtureVersion  string            `json:"fixture_version"`
	SourceRevisions map[string]string `json:"source_revisions"`
	InitialRelease  InitialRelease    `json:"initial_release"`
	Events          []EventSpec       `json:"events"`
	Expected        Expected          `json:"expected"`
	ReviewAction    string            `json:"review_action"`
	TaskCases       TaskCases         `json:"task_cases"`
	// Assertions are the IDs of the checks the scenario must record. A
	// scenario that records fewer, or others, fails.
	Assertions []string `json:"expected_assertions"`
}

// InitialRelease is the release a scenario starts from. The base tree is the
// reviewed execution corpus; StalePages are taken from the stale corpus
// instead, so the scenario starts with exactly that wrong guidance.
type InitialRelease struct {
	Base       string   `json:"base"`
	StalePages []string `json:"stale_pages"`
	// Absent pages are removed from the base tree.
	Absent []string `json:"absent_pages,omitempty"`
}

// EventSpec is a signal of a scenario: a kind and a count of distinct runs.
type EventSpec struct {
	Kind      string `json:"kind"`
	Runs      int    `json:"runs"`
	ErrorCode string `json:"error_code,omitempty"`
	Note      string `json:"note,omitempty"`
}

// Expected is what the scenario must decide.
type Expected struct {
	Gap          string `json:"gap"`
	Decision     string `json:"decision"`
	CuratorMode  string `json:"curator_mode"`
	ProofKind    string `json:"proof_kind,omitempty"`
	RequiresFlip bool   `json:"requires_fail_to_pass"`
}

// TaskCases names the execution cases that judge a scenario. Linked cases are
// the ones an explicit gap link names. Held-out cases are never shown to the
// curator and are not linked to a gap.
type TaskCases struct {
	Linked    []string `json:"linked"`
	HeldOut   []string `json:"held_out"`
	Unrelated []string `json:"unrelated,omitempty"`
}

// LoadManifest reads and validates the manifest at path.
func LoadManifest(path string) (Manifest, []byte, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- repository fixture path chosen by the caller
	if err != nil {
		return Manifest{}, nil, err
	}
	var m Manifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, nil, fmt.Errorf("showcase manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, nil, err
	}
	return m, raw, nil
}

// Digest is the SHA-256 of the manifest file bytes.
func Digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Validate checks the manifest is complete and self-consistent.
func (m Manifest) Validate() error {
	if m.SchemaVersion != 1 {
		return errors.New("showcase manifest: unsupported schema_version")
	}
	if m.FixtureVersion != FixtureVersion {
		return fmt.Errorf("showcase manifest: fixture_version %q, want %q", m.FixtureVersion, FixtureVersion)
	}
	if !m.Synthetic {
		return errors.New("showcase manifest: must be labelled synthetic")
	}
	if len(m.Scenarios) != len(ScenarioIDs) {
		return fmt.Errorf("showcase manifest: %d scenarios, want %d", len(m.Scenarios), len(ScenarioIDs))
	}
	for i, s := range m.Scenarios {
		if s.ScenarioID != ScenarioIDs[i] {
			return fmt.Errorf("showcase manifest: scenario %d is %q, want %q", i, s.ScenarioID, ScenarioIDs[i])
		}
		if s.FixtureVersion != FixtureVersion {
			return fmt.Errorf("scenario %s: fixture_version %q", s.ScenarioID, s.FixtureVersion)
		}
		if s.Name == "" || s.InitialRelease.Base == "" || s.ReviewAction == "" || s.Expected.Decision == "" || s.Expected.CuratorMode == "" {
			return fmt.Errorf("scenario %s: name, initial_release, review_action and expected are required", s.ScenarioID)
		}
		if len(s.Assertions) == 0 {
			return fmt.Errorf("scenario %s: expected_assertions are required", s.ScenarioID)
		}
		seen := map[string]bool{}
		for _, a := range s.Assertions {
			if !idPattern.MatchString(a) || seen[a] {
				return fmt.Errorf("scenario %s: assertion id %q is invalid or repeated", s.ScenarioID, a)
			}
			seen[a] = true
		}
		for _, c := range append(slices.Clone(s.TaskCases.Linked), s.TaskCases.HeldOut...) {
			if !idPattern.MatchString(c) {
				return fmt.Errorf("scenario %s: task case id %q is invalid", s.ScenarioID, c)
			}
		}
		for name, rev := range s.SourceRevisions {
			if name == "" || rev == "" {
				return fmt.Errorf("scenario %s: empty source revision", s.ScenarioID)
			}
		}
	}
	return nil
}

// Scenario returns the spec with the given ID.
func (m Manifest) Scenario(id string) (ScenarioSpec, bool) {
	for _, s := range m.Scenarios {
		if s.ScenarioID == id {
			return s, true
		}
	}
	return ScenarioSpec{}, false
}
