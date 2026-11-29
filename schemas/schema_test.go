package schemas_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestExamplesMatchSchemas(t *testing.T) {
	root := repoRoot(t)
	cases := []struct {
		schema  string
		example string
	}{
		{"schemas/gap-report.schema.json", "schemas/examples/gap-report.json"},
		{"schemas/proposal.schema.json", "schemas/examples/proposal.json"},
		{"schemas/learning-candidate.schema.json", "schemas/examples/learning-candidates.json"},
		{"schemas/proposal.schema.json", "schemas/examples/proposal-v2.json"},
		{"schemas/curator-decision.schema.json", "schemas/examples/curator-decision.json"},
		{"schemas/feedback.schema.json", "schemas/examples/feedback.json"},
		{"schemas/feedback.schema.json", "schemas/examples/feedback-page.json"},
		{"schemas/procedure-candidate.schema.json", "schemas/examples/procedure-candidate.json"},
	}
	for _, tc := range cases {
		t.Run(tc.example, func(t *testing.T) {
			compiler := jsonschema.NewCompiler()
			schemaPath := filepath.Join(root, tc.schema)
			if err := compiler.AddResource(schemaPath, mustDecode(t, schemaPath)); err != nil {
				t.Fatal(err)
			}
			schema, err := compiler.Compile(schemaPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(mustDecode(t, filepath.Join(root, tc.example))); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func mustDecode(t *testing.T, path string) any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var value any
	if err := json.NewDecoder(f).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	return filepath.Dir(filepath.Dir(file))
}

func compileSchema(t *testing.T, root, name string) *jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	path := filepath.Join(root, name)
	if err := compiler.AddResource(path, mustDecode(t, path)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// Test26ExperienceExamplesMatchSchema: the shipped example and the banking
// fixture both satisfy the published batch schema and the Go decoder.
func Test26ExperienceExamplesMatchSchema(t *testing.T) {
	root := repoRoot(t)
	schema := compileSchema(t, root, "schemas/experience-envelope.schema.json")
	for _, doc := range []string{"schemas/examples/experience-batch.json", "examples/banking/experience/native-batch.json"} {
		if err := schema.Validate(mustDecode(t, filepath.Join(root, doc))); err != nil {
			t.Errorf("%s: %v", doc, err)
		}
		raw, err := os.ReadFile(filepath.Join(root, doc))
		if err != nil {
			t.Fatal(err)
		}
		batch, err := experience.DecodeBatch(raw, experience.DefaultLimits())
		if err != nil {
			t.Fatalf("%s: %v", doc, err)
		}
		for _, event := range batch.Events {
			if _, rej := experience.DecodeEvent(event, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), experience.DefaultLimits()); rej != nil {
				t.Errorf("%s: %v", doc, rej)
			}
		}
	}
}

// Test26ExperienceSchemaAgreesWithDecoder: for structural cases the JSON schema
// and the server decoder give the same verdict, so the published contract does
// not drift from the implementation.
func Test26ExperienceSchemaAgreesWithDecoder(t *testing.T) {
	schema := compileSchema(t, repoRoot(t), "schemas/experience-envelope.schema.json")
	const sha = "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"
	ref := `{"uri":"kb://banking/a","release_sha":"` + sha + `"}`
	ev := func(typ, extra string) string {
		if extra != "" {
			extra = "," + extra
		}
		return `{"schema_version":1,"client_event_id":"e1","run_id":"r1","event_type":"` + typ + `","occurred_at":"2026-11-02T11:00:00Z","sequence":0` + extra + `}`
	}
	cases := []struct {
		name  string
		event string
		valid bool
	}{
		{"minimal started", ev("run.started", ""), true},
		{"completed with check", ev("run.completed", `"attributes":{"check_ref":"ci-1","check_outcome":"failure"}`), true},
		{"check ref alone", ev("run.completed", `"attributes":{"check_ref":"ci-1"}`), false},
		{"retrieved with ref", ev("knowledge.retrieved", `"knowledge_refs":[`+ref+`]`), true},
		{"retrieved without ref", ev("knowledge.retrieved", ""), false},
		{"started with ref", ev("run.started", `"knowledge_refs":[`+ref+`]`), false},
		{"duplicate refs", ev("knowledge.used", `"knowledge_refs":[`+ref+`,`+ref+`]`), false},
		{"tool with name", ev("tool.completed", `"tool_name":"q","outcome":"success","duration_ms":5`), true},
		{"tool without name", ev("tool.completed", ""), false},
		{"name on run", ev("run.started", `"tool_name":"q"`), false},
		{"outcome on started", ev("run.started", `"outcome":"success"`), false},
		{"unknown event type", ev("run.exploded", ""), false},
		{"unknown field", ev("run.started", `"prompt":"hi"`), false},
		{"unknown attribute", ev("run.started", `"attributes":{"transcript":"hi"}`), false},
		{"negative sequence", strings.Replace(ev("run.started", ""), `"sequence":0`, `"sequence":-1`, 1), false},
		{"offset timestamp", strings.Replace(ev("run.started", ""), "11:00:00Z", "11:00:00+02:00", 1), false},
		{"zero trace", ev("run.started", `"trace_id":"`+strings.Repeat("0", 32)+`"`), false},
		{"good trace", ev("run.started", `"trace_id":"0af7651916cd43dd8448eb211c80319c","span_id":"b7ad6b7169203331"`), true},
		{"parent without span", ev("run.started", `"parent_span_id":"b7ad6b7169203331"`), false},
		{"http ref", ev("knowledge.used", `"knowledge_refs":[{"uri":"https://x.example/a","release_sha":"`+sha+`"}]`), false},
		{"unknown sha", ev("knowledge.used", `"knowledge_refs":[{"uri":"kb://a","release_sha":"unknown"}]`), true},
		{"negative duration", ev("run.completed", `"duration_ms":-1`), false},
		{"text on correction", ev("human.corrected", `"correction_text":"wrong key"`), true},
		{"text on run", ev("run.completed", `"correction_text":"x"`), false},
		{"string schema version", strings.Replace(ev("run.started", ""), `"schema_version":1`, `"schema_version":"1"`, 1), false},
		{"future schema version", strings.Replace(ev("run.started", ""), `"schema_version":1`, `"schema_version":2`, 1), false},
	}
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	lim := experience.DefaultLimits()
	lim.AllowCorrectionText = true
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var doc any
			if err := json.Unmarshal([]byte(tc.event), &doc); err != nil {
				t.Fatal(err)
			}
			batch := map[string]any{"schema_version": 1, "events": []any{doc}}
			if got := schema.Validate(batch) == nil; got != tc.valid {
				t.Errorf("schema valid = %t, want %t", got, tc.valid)
			}
			_, rej := experience.DecodeEvent([]byte(tc.event), now, lim)
			if got := rej == nil; got != tc.valid {
				t.Errorf("decoder valid = %t, want %t (%v)", got, tc.valid, rej)
			}
		})
	}
}

// Test28DecisionSchemaAgreesWithTheGoType: a decision built by the curator and
// every abstention shape satisfy the published schema, and shapes the validators
// forbid do not.
func Test28DecisionSchemaAgreesWithTheGoType(t *testing.T) {
	schema := compileSchema(t, repoRoot(t), "schemas/curator-decision.schema.json")
	roundTrip := func(d curator.ProposalDecision) any {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	span := curator.EvidenceSpan{SnapshotID: "s", EvidenceID: "e", Digest: curator.DigestOf("x"), StartByte: 0, EndByte: 1, StartLine: 1, EndLine: 1, QuoteSHA256: curator.Sha256Hex([]byte("x"))}
	update := curator.ProposalDecision{SchemaVersion: curator.SchemaVersion, Decision: curator.DecisionUpdate, Method: "model", Summary: "s", Risk: "medium",
		BaseSHA: "sha", BaseTreeDigest: "tree", Edits: []curator.Edit{{Path: "a.md", Old: "o", New: "n", ClaimIDs: []string{"c1"}}},
		Claims:     []curator.Claim{{Claim: "c", EvidenceIDs: []string{"e"}, ID: "c1", Subject: "s", Predicate: "p", Value: "v", Scope: "workspace", Spans: []curator.EvidenceSpan{span}}},
		Operations: []curator.Operation{{Kind: "replace", Path: "a.md", Hunks: 1, Bytes: 1, ClaimIDs: []string{"c1"}}}}
	abstain := curator.ProposalDecision{SchemaVersion: curator.SchemaVersion, Decision: curator.DecisionInsufficient, Method: "none", AbstainReason: curator.ReasonBudget,
		Summary: "stopped", Risk: "low", Budget: curator.BudgetUse{ModelCalls: 4, Exhausted: "model-calls"}}
	for name, d := range map[string]curator.ProposalDecision{"update": update, "abstention": abstain} {
		if err := schema.Validate(roundTrip(d)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := abstain
	bad.Decision = "auto-merge"
	worse := abstain
	worse.Edits = update.Edits
	noClaims := update
	noClaims.Claims = nil
	for name, d := range map[string]curator.ProposalDecision{"unknown decision": bad, "abstention with edits": worse, "update without claims": noClaims} {
		if err := schema.Validate(roundTrip(d)); err == nil {
			t.Errorf("%s validated", name)
		}
	}
}

// 29: the feedback schema refuses the fields a client must never set.
func Test29FeedbackSchemaRejectsServerAssignedFields(t *testing.T) {
	root := repoRoot(t)
	schema := compileSchema(t, root, "schemas/feedback.schema.json")
	valid := mustDecode(t, filepath.Join(root, "schemas/examples/feedback.json")).(map[string]any)
	for _, field := range []string{"actor_id", "actor_role", "workspace_id", "authority", "channel", "status", "classification"} {
		forged := map[string]any{}
		for k, v := range valid {
			forged[k] = v
		}
		forged[field] = "x"
		if err := schema.Validate(forged); err == nil {
			t.Errorf("a submission naming %q was valid", field)
		}
	}
	tooLong := map[string]any{}
	for k, v := range valid {
		tooLong[k] = v
	}
	tooLong["observation"] = strings.Repeat("a", 4097)
	if err := schema.Validate(tooLong); err == nil {
		t.Error("an oversize observation was valid")
	}
}
