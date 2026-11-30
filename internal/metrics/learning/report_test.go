package learning_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	path := filepath.Join(metricstest.RepoRoot(t), "schemas", "learning-metrics.schema.json")
	raw, err := os.ReadFile(path) // #nosec G304 -- repository schema
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(path, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validate(t *testing.T, schema *jsonschema.Schema, raw []byte) error {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return schema.Validate(doc)
}

// 36-F: the JSON and the Markdown report are the same figures. Every metric row,
// every detail and every breakdown group in the JSON appears in the Markdown with
// the same text, and the Markdown holds no figure the JSON does not.
func Test36FJSONAndMarkdownAgree(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) { p.Breakdown = learning.ByTaskKind })
	rawJSON, err := learning.Render(rep, learning.FormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	md, err := learning.Render(rep, learning.FormatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	var decoded learning.Report
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	text := string(md)
	if learning.Markdown(decoded) != text {
		t.Errorf("rendering the decoded JSON gives a different Markdown report")
	}
	rows := 0
	for _, m := range decoded.Metrics {
		row := fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %s | %d | %s | ", m.ID, learning.CohortLabel(m.Cohort), m.Evidence, learning.Num(m.Value), m.Unit,
			learning.Int(m.Numerator), learning.Int(m.Denominator), m.SampleSize, m.Status)
		if !strings.Contains(text, row) {
			t.Errorf("Markdown lacks the row %q", row)
		}
		rows++
		for _, d := range m.Details {
			if !strings.Contains(text, fmt.Sprintf("- %s: %s %s", d.Name, learning.Num(d.Value), d.Unit)) {
				t.Errorf("Markdown lacks detail %s of %s", d.Name, m.ID)
			}
		}
		if m.Breakdown != nil {
			for _, g := range m.Breakdown.Groups {
				if !strings.Contains(text, fmt.Sprintf("%s: %s (%d / %d) %s", g.Key, learning.Num(g.Value), g.Numerator, g.Denominator, g.Status)) {
					t.Errorf("Markdown lacks group %s", g.Key)
				}
			}
		}
	}
	if got := strings.Count(text, "\n| ") - 1; got != rows { // the header row has no figure
		t.Errorf("Markdown has %d metric rows, JSON has %d", got, rows)
	}
	for _, want := range []string{"[from,to)", "UTC", "as_of", "Reading rules", "Data completeness", "Definitions", "not proof of causality"} {
		if !strings.Contains(text, want) {
			t.Errorf("Markdown lacks %q", want)
		}
	}
	// Rendering is deterministic.
	again, _ := learning.Render(rep, learning.FormatMarkdown)
	if !bytes.Equal(md, again) {
		t.Errorf("rendering changed between calls")
	}
	if _, err := learning.Render(rep, "csv"); err == nil {
		t.Errorf("an unknown format must be refused")
	}
}

// 36-F: the report validates against its published schema, with and without
// filters and breakdowns, and the schema refuses the mistakes that matter.
func Test36FReportMatchesTheSchema(t *testing.T) {
	r := newRig(t, 60)
	schema := compileSchema(t)
	for name, mutate := range map[string]func(*learning.Params){
		"plain":        func(*learning.Params) {},
		"breakdown":    func(p *learning.Params) { p.Breakdown = learning.ByTaskKind },
		"task kind":    func(p *learning.Params) { p.TaskKind = "payment-reconciliation" },
		"release":      func(p *learning.Params) { p.Release = r.fx.RunReleases["A"] },
		"empty window": func(p *learning.Params) { p.From, p.To = at("2027-01-01T00:00:00Z"), at("2027-01-31T00:00:00Z") },
	} {
		raw, err := learning.JSON(r.compute(mutate))
		if err != nil {
			t.Fatal(err)
		}
		if err := validate(t, schema, raw); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	raw, _ := learning.JSON(r.compute())
	mutations := map[string]func(map[string]any){
		"extra field":          func(d map[string]any) { d["note"] = "x" },
		"wrong schema version": func(d map[string]any) { d["schema_version"] = 2 },
		"range over 90 days":   func(d map[string]any) { d["range"].(map[string]any)["days"] = 91 },
		"unknown metric id":    func(d map[string]any) { d["metrics"].([]any)[0].(map[string]any)["id"] = "vanity_count" },
		"bad status":           func(d map[string]any) { d["metrics"].([]any)[0].(map[string]any)["status"] = "great" },
		"unavailable with a value": func(d map[string]any) {
			m := d["metrics"].([]any)[0].(map[string]any)
			m["status"], m["reason"], m["value"] = "unavailable", "source_unavailable", 0.5
		},
		"zero denominator with a value": func(d map[string]any) {
			m := d["metrics"].([]any)[0].(map[string]any)
			m["denominator"], m["value"] = 0, 0.0
		},
		"missing definitions": func(d map[string]any) { delete(d, "definitions") },
	}
	for name, mutate := range mutations {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		mutate(doc)
		mutated, _ := json.Marshal(doc)
		if validate(t, schema, mutated) == nil {
			t.Errorf("the schema accepts %q", name)
		}
	}
	// Every metric ID of the registry is in the schema, and nothing else.
	var s struct {
		Defs struct {
			ID struct {
				Enum []string `json:"enum"`
			} `json:"metricId"`
		} `json:"$defs"`
	}
	schemaRaw, _ := os.ReadFile(filepath.Join(metricstest.RepoRoot(t), "schemas", "learning-metrics.schema.json")) // #nosec G304 -- repository schema
	if err := json.Unmarshal(schemaRaw, &s); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range learning.Registry() {
		ids = append(ids, d.ID)
	}
	if strings.Join(ids, ",") != strings.Join(s.Defs.ID.Enum, ",") || len(ids) != 13 {
		t.Errorf("registry %v, schema %v", ids, s.Defs.ID.Enum)
	}
}

// 36-F: the synthetic sample report in schemas/examples is the report of the
// fixture. It is regenerated with AKF_UPDATE_SAMPLES=1, and otherwise compared,
// so a change to a metric cannot leave the sample describing something else.
func Test36FSampleReportIsTheFixtureReport(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) { p.Breakdown = learning.ByTaskKind })
	rep.Workspace = "banking-fixture"
	got, err := learning.JSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	sample := filepath.Join(metricstest.RepoRoot(t), "schemas", "examples", "learning-metrics.json")
	if os.Getenv("AKF_UPDATE_SAMPLES") == "1" {
		if err := os.WriteFile(sample, got, 0o600); err != nil { // #nosec G306 -- repository sample
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(sample) // #nosec G304 -- repository sample
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("schemas/examples/learning-metrics.json is not the fixture report. Regenerate it with AKF_UPDATE_SAMPLES=1 go test ./internal/metrics/learning -run Test36FSample")
	}
	if err := validate(t, compileSchema(t), want); err != nil {
		t.Error(err)
	}
	if !r.fx.Synthetic || !strings.Contains(r.fx.Label, "SYNTHETIC") {
		t.Errorf("the fixture must be labelled synthetic")
	}
}

// 36-F: a report runs inside its query budget. The number of statements is fixed
// whatever the amount of data, a breakdown adds one, and a budget that is too
// small fails the report instead of returning part of one.
func Test36FQueryBudgetIsRespected(t *testing.T) {
	r := newRig(t, 60)
	full := r.compute()
	empty := r.compute(func(p *learning.Params) { p.From, p.To = at("2027-01-01T00:00:00Z"), at("2027-01-31T00:00:00Z") })
	if full.Budget.Queries != empty.Budget.Queries || full.Budget.Queries > full.Budget.MaxQueries || full.Budget.MaxQueries != learning.MaxQueries {
		t.Errorf("queries: full %d, empty %d, max %d", full.Budget.Queries, empty.Budget.Queries, full.Budget.MaxQueries)
	}
	if broken := r.compute(func(p *learning.Params) { p.Breakdown = learning.ByTaskKind }); broken.Budget.Queries != full.Budget.Queries+1 {
		t.Errorf("a breakdown adds one query: %d vs %d", broken.Budget.Queries, full.Budget.Queries)
	}
	small := r.service()
	small.QueryBudget = full.Budget.Queries - 1
	rep, err := small.Compute(context.Background(), r.params())
	if !errors.Is(err, learning.ErrBudget) || len(rep.Metrics) != 0 {
		t.Errorf("an exhausted budget returns no report: %v %d rows", err, len(rep.Metrics))
	}
	over := r.service()
	over.QueryBudget = 10000
	if got, err := over.Compute(context.Background(), r.params()); err != nil || got.Budget.MaxQueries != learning.MaxQueries {
		t.Errorf("the budget cannot be raised past the maximum: %v %d", err, got.Budget.MaxQueries)
	}
	if full.Budget.StatementTimeoutMS != 5000 {
		t.Errorf("statement timeout %d", full.Budget.StatementTimeoutMS)
	}
}

// 36-F: an unreachable database is an error and never a report of zeros.
func Test36FUnavailableDatabaseIsNotSuccess(t *testing.T) {
	r := newRig(t, 60)
	svc := r.service()
	r.app.Close()
	rep, err := svc.Compute(context.Background(), r.params())
	if !errors.Is(err, learning.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	if len(rep.Metrics) != 0 || rep.Workspace != "" {
		t.Errorf("a failed report carries figures: %+v", rep)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.service().Compute(ctx, r.params()); err == nil {
		t.Errorf("a cancelled request must not succeed")
	}
}

// 36-F: the report is a pure function of the stored rows, the request and the
// configuration. Recomputing gives the same bytes, and a different config digest
// is visible when a threshold changes.
func Test36FRecomputationIsDeterministic(t *testing.T) {
	r := newRig(t, 60)
	a := normalised(t, r.compute(func(p *learning.Params) { p.Breakdown = learning.ByRelease }))
	for n := 0; n < 3; n++ {
		if b := normalised(t, r.compute(func(p *learning.Params) { p.Breakdown = learning.ByRelease })); a != b {
			t.Fatalf("recomputation %d differs", n)
		}
	}
	other := r.service()
	other.Config.MinSample = 99
	rep, err := other.Compute(context.Background(), r.params())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Versions.ConfigDigest == r.compute().Versions.ConfigDigest {
		t.Errorf("a changed threshold must change the config digest")
	}
	if find(t, rep, learning.TaskSuccessRate, nil).Status != learning.StatusInsufficientData {
		t.Errorf("a higher minimum sample makes a cohort of 10 insufficient")
	}
}

// 36-F: reading a report is audited without recording any figure, and the audit
// record holds no identifier of a run, a gap or a proposal.
func Test36FAccessIsAuditedWithoutValues(t *testing.T) {
	r := newRig(t, 60)
	rep := r.compute(func(p *learning.Params) { p.TaskKind = "payment-reconciliation" })
	svc := r.service()
	if err := svc.RecordAccess(context.Background(), "reviewer-1", "api", "json", rep); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordAccess(context.Background(), "operator-1", "cli", "markdown", rep); err != nil {
		t.Fatal(err)
	}
	var actions []string
	var details []string
	err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgxTx) error {
		rows, err := tx.Query(ctx, `SELECT action, details::text FROM audit_events WHERE workspace_id = $1 AND object_type = 'learning_metrics' ORDER BY chain_seq`, r.ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a, d string
			if err := rows.Scan(&a, &d); err != nil {
				return err
			}
			actions, details = append(actions, a), append(details, d)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 || actions[0] != "learning-metrics-read" || actions[1] != "learning-metrics-exported" {
		t.Fatalf("audit actions %v", actions)
	}
	for _, d := range details {
		for _, forbidden := range []string{"r01", "g01", "p1", "numerator", "denominator", "value", r.ids.Gaps["g01"]} {
			if strings.Contains(d, `"`+forbidden+`"`) || strings.Contains(d, forbidden+`"`) && forbidden == r.ids.Gaps["g01"] {
				t.Errorf("the audit record holds %q: %s", forbidden, d)
			}
		}
		if !strings.Contains(d, "payment-reconciliation") || !strings.Contains(d, "rows_by_status") {
			t.Errorf("the audit record omits the request: %s", d)
		}
	}
}
