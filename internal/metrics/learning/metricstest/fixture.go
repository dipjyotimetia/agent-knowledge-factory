// Package metricstest loads the synthetic learning metrics fixture and seeds it
// into a workspace. It is used by tests and by the demo only. The fixture
// (examples/banking/tests/metrics-fixture.json) is invented: every expected
// value in it is calculated by hand from the rows it declares, and none of it is
// a measurement of a real system or a target.
package metricstest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// Fixture is the parsed fixture document.
type Fixture struct {
	SchemaVersion int    `json:"schema_version"`
	Synthetic     bool   `json:"synthetic"`
	Label         string `json:"label"`
	Window        struct {
		From, To, AsOf time.Time
	} `json:"-"`
	RawWindow   map[string]time.Time `json:"window"`
	Releases    map[string]Release   `json:"releases"`
	RunReleases map[string]string    `json:"run_releases"`
	Runs        []Run                `json:"runs"`
	Candidates  []Candidate          `json:"candidates"`
	Feedback    []Feedback           `json:"feedback"`
	Retrieval   []Retrieval          `json:"retrieval"`
	Gaps        []Gap                `json:"gaps"`
	Proposals   []Proposal           `json:"proposals"`
	Receipts    []Receipt            `json:"receipts"`
	Quarantines []Incident           `json:"quarantines"`
	Revocations []Incident           `json:"revocations"`
	Replay      Replay               `json:"replay"`
	CrossTenant *Fixture             `json:"cross_tenant"`
	Config      Config               `json:"config"`
	Expected    Expected             `json:"expected"`
}

// Release names a release of the fixture.
type Release struct {
	GitSHA string `json:"git_sha"`
}

// Run is one agent run, expanded into real experience events.
type Run struct {
	ID          string    `json:"id"`
	Task        string    `json:"task"`
	Release     string    `json:"release"`
	Outcome     string    `json:"outcome"`
	Check       string    `json:"check"`
	CompletedAt time.Time `json:"completed_at"`
	// ReceivedAt overrides the receive clock, to place a late arrival.
	ReceivedAt  *time.Time `json:"received_at"`
	Corrections int        `json:"corrections"`
	Classified  string     `json:"classified"`
	// Deliveries delivers the same events more than once, as a retrying client does.
	Deliveries int `json:"deliveries"`
	// ConflictingOutcome adds a second run.completed that disagrees.
	ConflictingOutcome string `json:"conflicting_outcome"`
	Incomplete         bool   `json:"incomplete"`
}

// Candidate is a learning candidate and the runs that evidence it.
type Candidate struct {
	ID         string    `json:"id"`
	Status     string    `json:"status"`
	EligibleAt time.Time `json:"eligible_at"`
	Signals    []struct {
		Run     string `json:"run"`
		Counted bool   `json:"counted"`
	} `json:"signals"`
}

// Feedback is a classified human correction of a run.
type Feedback struct {
	Run       string    `json:"run"`
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"created_at"`
}

// Retrieval is one logged retrieval.
type Retrieval struct {
	At   time.Time `json:"at"`
	Hits int       `json:"hits"`
}

// Gap is a gap with its lifecycle events and release effect.
type Gap struct {
	ID           string    `json:"id"`
	Task         string    `json:"task"`
	CreatedAt    time.Time `json:"created_at"`
	State        string    `json:"state"`
	CanonicalOf  string    `json:"canonical_of"`
	RecurrenceOf string    `json:"recurrence_of"`
	ProofKind    string    `json:"proof_kind"`
	Events       []struct {
		To string    `json:"to"`
		At time.Time `json:"at"`
	} `json:"events"`
	Effect *struct {
		Effect     string `json:"effect"`
		Release    string `json:"release"`
		Comparison string `json:"comparison"`
	} `json:"effect"`
}

// Proposal is a proposal with its merge receipt and linked attempt usage.
type Proposal struct {
	ID           string     `json:"id"`
	Gaps         []string   `json:"gaps"`
	PR           *int       `json:"pr"`
	CreatedAt    time.Time  `json:"created_at"`
	MergedAt     *time.Time `json:"merged_at"`
	Release      string     `json:"release"`
	Model        string     `json:"model"`
	InputTokens  int        `json:"input_tokens"`
	OutputTokens int        `json:"output_tokens"`
	Attempt      *struct {
		ModelCalls   int `json:"model_calls"`
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"attempt"`
}

// Receipt is a candidate publication receipt.
type Receipt struct {
	ID                  string    `json:"id"`
	CreatedAt           time.Time `json:"created_at"`
	Outcome             string    `json:"outcome"`
	Reason              string    `json:"reason"`
	CriticalRegressions int       `json:"critical_regressions"`
	Release             string    `json:"release"`
}

// Incident is a quarantine or a revocation.
type Incident struct {
	At            time.Time `json:"at"`
	AffectedItems int       `json:"affected_items"`
}

// Replay is the replay dataset, its runners and its comparisons.
type Replay struct {
	Dataset struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Cases []struct {
			ID       string `json:"id"`
			TaskKind string `json:"task_kind"`
			Critical bool   `json:"critical"`
		} `json:"cases"`
	} `json:"dataset"`
	Runners     map[string]Runner `json:"runners"`
	Comparisons []Comparison      `json:"comparisons"`
}

// Runner names a runner and its configuration.
type Runner struct {
	Kind        string `json:"kind"`
	Mode        string `json:"mode"`
	Model       string `json:"model"`
	AgentConfig string `json:"agent_config"`
	ToolConfig  string `json:"tool_config"`
}

// Comparison is one replay comparison with its trials.
type Comparison struct {
	ID            string     `json:"id"`
	Runner        string     `json:"runner"`
	CandidateKind string     `json:"candidate_kind"`
	CandidateSHA  string     `json:"candidate_sha"`
	Repetitions   int        `json:"repetitions"`
	ReceiptAt     *time.Time `json:"receipt_at"`
	Trials        []Trial    `json:"trials"`
}

// Trial is one paired case and trial.
type Trial struct {
	Case                   string `json:"case"`
	Trial                  int    `json:"trial"`
	Baseline               string `json:"baseline"`
	Candidate              string `json:"candidate"`
	CandidateSafetyFailure bool   `json:"candidate_safety_failure"`
}

// Config is the metrics configuration the fixture's expected values assume.
type Config struct {
	MinSample      int `json:"min_sample"`
	MinReplayPairs int `json:"min_replay_pairs"`
	FollowUpDays   int `json:"follow_up_days"`
	SuppressBelow  int `json:"suppress_breakdown_below"`
	Tariff         *struct {
		Version           string `json:"version"`
		Currency          string `json:"currency"`
		InputMicrosPer1K  int64  `json:"input_micros_per_1k"`
		OutputMicrosPer1K int64  `json:"output_micros_per_1k"`
	} `json:"tariff"`
}

// Expected is the hand-calculated outcome of the fixture.
type Expected struct {
	All []Row `json:"all"`
}

// Row is one expected metric row. Value, Numerator and Denominator are nil
// when the row is expected to hold null.
type Row struct {
	ID          string            `json:"id"`
	Cohort      map[string]string `json:"cohort"`
	Numerator   *int64            `json:"numerator"`
	Denominator *int64            `json:"denominator"`
	SampleSize  *int64            `json:"sample_size"`
	Status      string            `json:"status"`
	Value       *float64          `json:"value"`
	Reason      string            `json:"reason"`
}

// Load reads the fixture from the repository.
func Load(t testing.TB) Fixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(RepoRoot(t), "examples/banking/tests/metrics-fixture.json")) // #nosec G304 -- repository fixture
	if err != nil {
		t.Fatal(err)
	}
	var f Fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("metrics fixture: %v", err)
	}
	f.Window.From, f.Window.To, f.Window.AsOf = f.RawWindow["from"], f.RawWindow["to"], f.RawWindow["as_of"]
	return f
}

// RepoRoot is the repository root.
func RepoRoot(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
}

// Cross returns the cross-tenant rows as a fixture of their own, with the
// release names of the parent. Seeding it into a second workspace puts another
// tenant's rows beside the first one's.
func (f Fixture) Cross() Fixture {
	x := *f.CrossTenant
	x.RunReleases, x.Releases, x.Window, x.RawWindow = f.RunReleases, f.Releases, f.Window, f.RawWindow
	return x
}

// Metrics is the configuration the fixture's expected values assume.
func (c Config) Metrics() config.Metrics {
	m := config.Metrics{MinSample: c.MinSample, MinReplayPairs: c.MinReplayPairs, FollowUpDays: c.FollowUpDays, SuppressBreakdownBelow: c.SuppressBelow}
	if c.Tariff != nil {
		m.Tariff = &config.MetricsTariff{Version: c.Tariff.Version, Currency: c.Tariff.Currency, InputMicrosPer1K: c.Tariff.InputMicrosPer1K, OutputMicrosPer1K: c.Tariff.OutputMicrosPer1K}
	}
	return m
}
