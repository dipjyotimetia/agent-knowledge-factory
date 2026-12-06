package demo_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// runShow runs a scenario once per process and returns its result without
// failing the caller, so a report can carry a failure it did not hide.
func runShow(t *testing.T, id string) showcase.ScenarioResult {
	t.Helper()
	e := entryFor(id)
	e.once.Do(func() { e.result = executeScenario(t, id) })
	if e.result.ID == "" {
		t.Errorf("scenario %s did not complete", id)
		return showcase.ScenarioResult{ID: id, Status: showcase.StatusFailed, Failures: []string{"the scenario did not complete"}}
	}
	return e.result
}

// buildReport assembles the report of a set of scenario results. Every number
// in it was read from the rows or receipts the scenarios left.
func buildReport(t *testing.T, results, live []showcase.ScenarioResult) showcase.Report {
	t.Helper()
	files := loadShow(t)
	retrievalRaw, err := os.ReadFile(files.retrievalPath) // #nosec G304 -- committed fixture
	if err != nil {
		t.Fatal(err)
	}
	runner := replay.FixtureRunner{}.Identity()
	cfg, err := json.Marshal(map[string]any{
		"execution_gate": map[string]any{"enabled": true, "runner": runner, "repetitions": 1, "policy": replay.DeterministicPolicy},
		"retrieval":      retrieval.DefaultConfig().Digest(),
		"agent_surface":  "remote-mcp-sections",
		"policy_digest":  "demo-v2-policy",
		"fixture":        showcase.FixtureVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cfg)
	retrievalSum := sha256.Sum256(retrievalRaw)
	temporal := "test-environment"
	if len(live) > 0 {
		temporal = "test-environment, and scenarios " + joinIDs(live) + " re-run on a live local server"
	}
	command := os.Getenv("AKF_DEMO_COMMAND")
	if command == "" {
		command = "go test ./internal/demo -run '^Test38ADemoV2SixScenarios$' -count=1"
	}
	rep := showcase.Report{
		SchemaVersion: showcase.ReportSchemaVersion, Label: showcase.Label, Synthetic: true,
		Commit: orUnknown(os.Getenv("AKF_DEMO_COMMIT")),
		Fixture: showcase.Fixture{Version: showcase.FixtureVersion, ManifestDigest: showcase.Digest(files.manifestRaw), ExecutionDatasetDigest: files.execDS.Digest(),
			RetrievalDatasetDigest: "sha256:" + hex.EncodeToString(retrievalSum[:]), ConfigDigest: "sha256:" + hex.EncodeToString(sum[:])},
		Runner: showcase.Runner{Execution: runner.Kind + "/" + runner.Version + " (deterministic, no model)", Model: "none; curator modes are deterministic extractors and a scripted mock model",
			Temporal: temporal, Forge: "in-memory fixture forge, human merge simulated by test-only HumanMerge", Database: "PostgreSQL 19 as the non-superuser RLS application role"},
		Commands:    []string{command},
		Scenarios:   results,
		Live:        live,
		Limitations: showcase.Limitations,
	}
	rep.Summarise()
	return rep
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown (set AKF_DEMO_COMMIT)"
	}
	return s
}

func joinIDs(results []showcase.ScenarioResult) string {
	var ids []string
	for _, r := range results {
		ids = append(ids, r.ID)
	}
	return strings.Join(ids, " and ")
}

// 38-A and 38-H: one command runs the six scenarios against the real stack with
// no credential, writes demo-report.json and a Markdown summary of the measured
// results, and fails when a scenario fails, is skipped or is missing. This is
// the test `make demo-v2` runs.
func Test38ADemoV2SixScenarios(t *testing.T) {
	var results []showcase.ScenarioResult
	for _, id := range showcase.ScenarioIDs {
		t.Run("scenario-"+id, func(t *testing.T) {
			res := runShow(t, id)
			if res.Status != showcase.StatusPassed {
				t.Errorf("scenario %s %s: %s", id, res.Status, strings.Join(res.Failures, "; "))
			}
			results = append(results, res)
		})
	}
	var live []showcase.ScenarioResult
	if os.Getenv("TEMPORAL_ADDRESS") != "" {
		for _, id := range liveScenarios {
			t.Run("live-"+id, func(t *testing.T) {
				res := executeScenarioLive(t, id)
				if res.Status != showcase.StatusPassed {
					t.Errorf("live scenario %s %s: %s", id, res.Status, strings.Join(res.Failures, "; "))
				}
				live = append(live, res)
			})
		}
	}
	rep := buildReport(t, results, live)
	dir := reportDir(t)
	raw, err := rep.JSON()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "demo-report.json", string(raw))
	writeFile(t, dir, "demo-report.md", rep.Markdown())
	t.Logf("report written to %s", dir)
	if err := rep.Verify(secretSentinel, "demo-rest-agent", showWebhookKey); err != nil {
		t.Fatalf("the report does not verify: %v", err)
	}
	if digest, err := rep.StableDigest(); err == nil {
		t.Logf("stable digest %s", digest)
	}
}

// 38-G: running every scenario a second time, on fresh workspaces, measures the
// same things. Timings, run-specific identifiers and free-text details are the
// only documented differences, and the stable digest leaves them out.
func Test38GRerunIsDeterministic(t *testing.T) {
	var first, second []showcase.ScenarioResult
	for _, id := range showcase.ScenarioIDs {
		first = append(first, showScenario(t, id))
	}
	for _, id := range showcase.ScenarioIDs {
		t.Run("rerun-"+id, func(t *testing.T) {
			second = append(second, executeScenario(t, id))
		})
	}
	a, b := buildReport(t, first, nil), buildReport(t, second, nil)
	da, err := a.StableDigest()
	if err != nil {
		t.Fatal(err)
	}
	db, err := b.StableDigest()
	if err != nil {
		t.Fatal(err)
	}
	if da != db {
		for i := range first {
			x, _ := json.Marshal(stableOf(first[i]))
			y, _ := json.Marshal(stableOf(second[i]))
			if string(x) != string(y) {
				t.Errorf("scenario %s measured something different the second time:\n%s\n%s", first[i].ID, x, y)
			}
		}
		t.Fatalf("stable digests differ: %s %s", da, db)
	}
}

func stableOf(s showcase.ScenarioResult) showcase.ScenarioResult {
	r := showcase.Report{Scenarios: []showcase.ScenarioResult{s}}
	raw, _ := json.Marshal(r)
	var back showcase.Report
	_ = json.Unmarshal(raw, &back)
	c := back.Scenarios[0]
	c.DurationMS, c.Evidence = 0, nil
	for i := range c.Safety {
		c.Safety[i].Detail = ""
	}
	for i := range c.Assertions {
		c.Assertions[i].Detail = ""
	}
	return c
}
