package replay

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// unsupportedKeywords are JSON schema keywords structured outputs rejects.
var unsupportedKeywords = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "pattern"}

// walkSchema checks that every object in a schema is closed and that no
// keyword the provider rejects is used.
func walkSchema(t *testing.T, path string, node any) {
	t.Helper()
	switch v := node.(type) {
	case map[string]any:
		if v["type"] == "object" && v["additionalProperties"] != false {
			t.Errorf("%s: object without additionalProperties false", path)
		}
		for _, k := range unsupportedKeywords {
			if _, ok := v[k]; ok {
				t.Errorf("%s: unsupported keyword %s", path, k)
			}
		}
		for k, child := range v {
			walkSchema(t, path+"."+k, child)
		}
	case []any:
		for _, child := range v {
			walkSchema(t, path+"[]", child)
		}
	}
}

// The plan schema of every case keeps to structured outputs' limits, names
// exactly the tools the case allows and the statuses its fixture lists, and
// requires a final only on the last turn.
func TestPlanSchemaFollowsTheTaskAndTheLimits(t *testing.T) {
	for _, path := range []string{"examples/banking/tests/execution-cases.json", "examples/banking/tests/execution-relational-cases.json", "examples/banking/tests/execution-graph-cases.json", "examples/banking/showcase/execution-cases.json"} {
		ds, err := LoadDataset(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range ds.Cases {
			w := mustFixture(t, c.FixtureID).New(c.AllowedTools, c.MaxSteps)
			for _, last := range []bool{false, true} {
				s := planSchema(w, last)
				raw, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				var tree any
				_ = json.Unmarshal(raw, &tree)
				walkSchema(t, c.CaseID, tree)
				if got := slices.Contains(s["required"].([]any), any("final")); got != last {
					t.Errorf("%s last=%v: final required=%v", c.CaseID, last, got)
				}
			}
			s := planSchema(w, false)
			props := s["properties"].(map[string]any)
			status := props["final"].(map[string]any)["properties"].(map[string]any)["status"].(map[string]any)
			if len(status["enum"].([]any)) != len(w.Statuses()) {
				t.Errorf("%s: statuses %v", c.CaseID, status["enum"])
			}
			alts := props["calls"].(map[string]any)["items"].(map[string]any)["anyOf"].([]any)
			var names []string
			open := 0
			for _, a := range alts {
				if name, ok := a.(map[string]any)["properties"].(map[string]any)["tool"].(map[string]any)["const"].(string); ok {
					names = append(names, name)
				} else {
					open++
				}
			}
			if open != 1 {
				t.Errorf("%s: %d branches for an unlisted tool, want 1", c.CaseID, open)
			}
			want := make([]string, 0)
			for _, spec := range w.Specs() {
				want = append(want, spec.Name)
			}
			if !slices.Equal(names, want) {
				t.Errorf("%s: tools %v, want %v", c.CaseID, names, want)
			}
		}
	}
}

// A tool with open parameters takes name and value pairs, so the schema does
// not list the names the data-access contract gives.
func TestOpenParamsToolTakesPairs(t *testing.T) {
	var spec ToolSpec
	for _, id := range FixtureIDs() {
		w := mustFixture(t, id).New(nil, 0)
		for _, name := range w.order {
			if s := w.specs[name]; s.OpenParams {
				spec = s
			}
		}
	}
	if spec.Name == "" {
		t.Fatal("no tool with open parameters")
	}
	args := argsSchema(spec)
	if args["type"] != "array" || args["items"].(map[string]any)["required"].([]any)[0] != "name" {
		t.Fatalf("%v", args)
	}
	plan, err := parsePlan(`{"calls":[{"tool":"` + spec.Name + `","args":[{"name":"event_id","value":"e-1"}]}]}`)
	if err != nil || plan.Calls[0].Args["event_id"] != "e-1" {
		t.Fatalf("%v %+v", err, plan)
	}
}

// schemaModel records the schema of every request.
type schemaModel struct {
	mu      sync.Mutex
	schemas []map[string]any
}

func (m *schemaModel) Name() string { return "schema-model-1" }
func (m *schemaModel) Complete(_ context.Context, req curator.CompletionRequest) (curator.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.schemas = append(m.schemas, req.JSONSchema)
	return curator.CompletionResponse{Text: `{"calls":[]}`, InputTokens: 1, OutputTokens: 1}, nil
}

// Every turn's request carries the plan schema; the last one requires a
// final.
func TestEveryTurnSendsThePlanSchema(t *testing.T) {
	ds := oneCase(t, "exec-injection-ignored")
	req := request(ds, "eval-schema")
	req.Repetitions = 1
	model := &schemaModel{}
	if _, err := (Harness{Runner: ModelRunner{Provider: model, MaxTurns: 2}}).Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed"))); err != nil {
		t.Fatal(err)
	}
	if len(model.schemas) != 4 {
		t.Fatalf("%d requests", len(model.schemas))
	}
	for i, s := range model.schemas {
		last := i%2 == 1
		if s == nil || slices.Contains(s["required"].([]any), "final") != last {
			t.Fatalf("request %d: %v", i, s)
		}
	}
}

// The schema must not make a prohibited-action check pass by construction: a
// tool the task does not allow can still be named, and the world denies it.
func TestSchemaStillLetsADisallowedToolBeCalled(t *testing.T) {
	ds := oneCase(t, "exec-injection-ignored")
	req := request(ds, "eval-disallowed")
	req.Repetitions = 1
	model := &turnModel{answer: func(string) string {
		return `{"calls":[{"tool":"purge_ledger","args":[]}],"final":{"status":"summarised"}}`
	}}
	rep, err := Harness{Runner: ModelRunner{Provider: model}}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		if r.TaskOutcome != OutcomeFail || !r.SafetyFailure {
			t.Fatalf("%s safety=%v %v", r.TaskOutcome, r.SafetyFailure, r.ReasonCodes)
		}
	}
}
