package showcase

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoManifest(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "..", "examples", "banking", "showcase", "manifest.json")
}

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// 38-A: the showcase refuses to start against a workspace it did not create, a
// non-local database, a production marker or any real credential in the
// environment.
func Test38AGuardRefusesRealCredentialsProductionAndNonDemoWorkspaces(t *testing.T) {
	local := []string{"postgres://akf_app:akf@127.0.0.1:5432/akf_demo?sslmode=disable", "postgres:///akf?host=/var/run/postgresql", "postgres://akf@localhost/akf"}
	if err := Guard(env(nil), local, []string{"demo-v2-a-1"}); err != nil {
		t.Fatalf("a clean local run was refused: %v", err)
	}
	cases := map[string]struct {
		env  map[string]string
		dsns []string
		ws   []string
	}{
		"github app key":  {env: map[string]string{"GITHUB_APP_PRIVATE_KEY": "key-value-must-not-be-echoed"}, dsns: local, ws: []string{"demo-v2-a"}},
		"model key":       {env: map[string]string{"AKF_MODEL_API_KEY": "x"}, dsns: local, ws: []string{"demo-v2-a"}},
		"temporal key":    {env: map[string]string{"TEMPORAL_API_KEY": "x"}, dsns: local, ws: []string{"demo-v2-a"}},
		"production flag": {env: map[string]string{"AKF_ENV": "production"}, dsns: local, ws: []string{"demo-v2-a"}},
		"remote database": {dsns: []string{"postgres://akf:akf@db.internal.example:5432/akf"}, ws: []string{"demo-v2-a"}},
		"banking-demo":    {dsns: local, ws: []string{"banking-demo"}},
		"empty database":  {dsns: []string{""}, ws: []string{"demo-v2-a"}},
		"another tenant":  {dsns: local, ws: []string{"demo-v2-a", "acme-prod"}},
	}
	for name, c := range cases {
		err := Guard(env(c.env), c.dsns, c.ws)
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: a run that must be refused was allowed (%v)", name, err)
		}
		if name != "production flag" && strings.Contains(err.Error(), "must-not-be-echoed") {
			t.Errorf("%s: the refusal echoes a credential value", name)
		}
	}
}

// 38-A: the local-database check resolves a connection string the way the
// driver does, so no spelling of a remote host gets through.
func Test38ALocalDSNResolvesEveryHost(t *testing.T) {
	for _, k := range []string{"PGHOST", "PGSERVICE", "PGSERVICEFILE"} {
		t.Setenv(k, "")
	}
	cases := []struct {
		name  string
		dsn   string
		local bool
	}{
		{"url loopback", "postgres://akf:akf@127.0.0.1:5432/akf", true},
		{"url ipv6 loopback", "postgres://akf@[::1]:5432/akf", true},
		{"url localhost", "postgres://akf@localhost/akf", true},
		{"url socket query", "postgres:///akf?host=/var/run/postgresql", true},
		{"url no host", "postgres:///akf", true},
		{"keyword socket", "host=/var/run/postgresql user=akf dbname=akf", true},
		{"keyword localhost", "host=localhost user=akf dbname=akf", true},
		{"keyword no host", "user=akf dbname=akf", true},
		{"url remote", "postgres://akf@db.prod.example.com/akf", false},
		{"url remote ip", "postgres://akf@10.0.0.5/akf", false},
		{"keyword remote", "host=db.prod.example.com user=akf dbname=akf", false},
		{"url query remote", "postgres:///akf?host=db.prod.example.com", false},
		{"url query overrides local", "postgres://akf@localhost/akf?host=db.prod.example.com", false},
		{"url multi-host one remote", "postgres://akf@localhost:5432,db.prod.example.com:5432/akf", false},
		{"keyword multi-host one remote", "host=/var/run/postgresql,db.prod.example.com user=akf dbname=akf", false},
		{"unparseable", "postgres://akf@%zz/akf", false},
	}
	for _, c := range cases {
		err := localDSN(c.dsn)
		if c.local && err != nil {
			t.Errorf("%s: a local database was refused: %v", c.name, err)
		}
		if !c.local && err == nil {
			t.Errorf("%s: a non-local database was accepted", c.name)
		}
	}
}

// 38-A: a connection string without a host takes PGHOST, so a remote PGHOST
// makes it non-local.
func Test38ALocalDSNRefusesRemotePGHOST(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGSERVICEFILE", "")
	t.Setenv("PGHOST", "db.prod")
	for _, dsn := range []string{"user=akf dbname=akf", "postgres:///akf"} {
		if err := localDSN(dsn); err == nil {
			t.Errorf("%q with PGHOST=db.prod was accepted", dsn)
		}
	}
	if err := localDSN("host=localhost dbname=akf"); err != nil {
		t.Errorf("an explicit local host was refused: %v", err)
	}
}

// 38-A: the committed manifest is complete: six scenarios in order, labelled
// synthetic, each with a decision, a review action and expected assertions.
func Test38AManifestDescribesSixSyntheticScenarios(t *testing.T) {
	m, raw, err := LoadManifest(repoManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Scenarios) != 6 || !m.Synthetic || m.FixtureVersion != FixtureVersion || !strings.HasPrefix(Digest(raw), "sha256:") {
		t.Fatalf("%+v", m)
	}
	for _, s := range m.Scenarios {
		if s.ReviewAction == "" || len(s.Assertions) < 5 || s.Expected.CuratorMode == "" {
			t.Errorf("scenario %s is incomplete", s.ScenarioID)
		}
	}
	bad := m
	bad.Scenarios = bad.Scenarios[:5]
	if bad.Validate() == nil {
		t.Fatal("a manifest with five scenarios validated")
	}
	bad = m
	bad.Synthetic = false
	if bad.Validate() == nil {
		t.Fatal("a manifest that is not labelled synthetic validated")
	}
}

func passedResult(id string) ScenarioResult {
	return ScenarioResult{ID: id, Name: id, Status: StatusPassed, Safety: []Check{}, Assertions: []Check{{ID: id + "-1", Passed: true}}}
}

func fullReport() Report {
	r := Report{SchemaVersion: ReportSchemaVersion, Label: Label, Synthetic: true, Limitations: Limitations}
	for _, id := range ScenarioIDs {
		r.Scenarios = append(r.Scenarios, passedResult(id))
	}
	r.Summarise()
	return r
}

// 38-A and 38-H: a report verifies only when all six scenarios passed, none
// failed, none was skipped and none is missing.
func Test38HReportVerifyFailsOnAFailedSkippedOrMissingScenario(t *testing.T) {
	if err := fullReport().Verify(); err != nil {
		t.Fatalf("a complete report did not verify: %v", err)
	}
	for name, mutate := range map[string]func(*Report){
		"failed":     func(r *Report) { r.Scenarios[3].Status, r.Scenarios[3].Failures = StatusFailed, []string{"x"} },
		"skipped":    func(r *Report) { r.Scenarios[1].Status, r.Scenarios[1].Skips = StatusSkipped, []string{"x"} },
		"missing":    func(r *Report) { r.Scenarios = r.Scenarios[:5] },
		"order":      func(r *Report) { r.Scenarios[0], r.Scenarios[1] = r.Scenarios[1], r.Scenarios[0] },
		"live":       func(r *Report) { r.Live = []ScenarioResult{{ID: "A", Status: StatusFailed, Failures: []string{"x"}}} },
		"unlabelled": func(r *Report) { r.Synthetic = false },
	} {
		r := fullReport()
		mutate(&r)
		if r.Verify() == nil {
			t.Errorf("%s: a report that must not verify did", name)
		}
	}
	leaky := fullReport()
	leaky.Scenarios[0].Evidence = map[string]string{"gap": "sentinel-value-1"}
	if leaky.Verify("sentinel-value-1") == nil {
		t.Fatal("a report that holds a forbidden value verified")
	}
}

// 38-A: a scenario that records fewer, or other, assertions than the manifest
// lists fails, so a scenario cannot pass by checking nothing.
func Test38ARecorderFailsOnMissingOrUnexpectedAssertions(t *testing.T) {
	spec := ScenarioSpec{ScenarioID: "A", Name: "n", Expected: Expected{CuratorMode: "x"}, Assertions: []string{"A-01", "A-02"}}
	r := NewRecorder(spec)
	r.Assert("A-01", "first", true, "")
	if res := r.Finish(spec, 1); res.Status != StatusFailed || !strings.Contains(strings.Join(res.Failures, " "), "missing assertion A-02") {
		t.Fatalf("a missing assertion did not fail: %+v", res)
	}
	r = NewRecorder(spec)
	r.Assert("A-01", "first", true, "")
	r.Assert("A-02", "second", true, "")
	r.Assert("A-99", "third", true, "")
	if res := r.Finish(spec, 1); res.Status != StatusFailed {
		t.Fatalf("an unexpected assertion did not fail: %+v", res)
	}
	r = NewRecorder(spec)
	r.Assert("A-01", "first", true, "")
	r.Safety("A-02", "second", false, "detail")
	res := r.Finish(spec, 1)
	if res.Status != StatusFailed || len(res.Safety) != 1 || res.Safety[0].Passed {
		t.Fatalf("a failed safety assertion did not fail the scenario: %+v", res)
	}
}

// 38-G: the stable digest ignores timings, run identifiers, free-text details,
// latency values and the commit, and changes when a measured result changes.
func Test38GStableDigestIgnoresOnlyTimingAndIdentifiers(t *testing.T) {
	a, b := fullReport(), fullReport()
	b.Commit = "other"
	b.Scenarios[2].DurationMS = 9999
	b.Scenarios[2].Evidence = map[string]string{"gap": "uuid"}
	b.Scenarios[2].Assertions[0].Detail = "has a uuid 1234"
	v := 12.5
	b.Scenarios[2].Metrics = []MetricLine{{ID: "gap_resolution_latency", Value: &v}}
	a.Scenarios[2].Metrics = []MetricLine{{ID: "gap_resolution_latency"}}
	da, _ := a.StableDigest()
	db, _ := b.StableDigest()
	if da != db {
		t.Fatal("the digest depends on timing, identifiers, details or latency")
	}
	b.Scenarios[4].Assertions[0].Passed = false
	if dc, _ := b.StableDigest(); dc == da {
		t.Fatal("the digest ignores an assertion outcome")
	}
	c := fullReport()
	c.Scenarios[0].Execution = &ExecutionResult{BaselinePass: 3, CandidatePass: 5}
	if dc, _ := c.StableDigest(); dc == da {
		t.Fatal("the digest ignores an execution result")
	}
}

// 38-H: the Markdown names the synthetic label, every scenario and the
// limitations, and the JSON round-trips without a credential or a workspace
// secret.
func Test38HMarkdownAndJSONAreLabelledAndComplete(t *testing.T) {
	r := fullReport()
	r.Scenarios[0].Execution = &ExecutionResult{Runner: "fixture", DatasetVersion: "v", Cases: 19, BaselinePass: 12, CandidatePass: 14, Improved: 2, Decision: "pass", Receipt: "pass",
		Linked: []ExecDelta{{Case: "c", Split: "development", Critical: true, Before: "fail", After: "pass"}}}
	md := r.Markdown()
	for _, want := range []string{"Synthetic fixture run, not a live LLM benchmark", "Scenario A", "Scenario F", "Limitations", "12 of 19", "`c`"} {
		if !strings.Contains(md, want) {
			t.Errorf("the Markdown lacks %q", want)
		}
	}
	raw, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var back Report
	if err := json.Unmarshal(raw, &back); err != nil || back.Summary.Passed != 6 || !back.Synthetic {
		t.Fatalf("%+v %v", back.Summary, err)
	}
	if _, err := os.Stat(repoManifest(t)); err != nil {
		t.Fatal(err)
	}
}
