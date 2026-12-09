package schemas_test

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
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
		{"schemas/data-access.schema.json", "schemas/examples/data-access-kafka.json"},
		{"schemas/data-access.schema.json", "schemas/examples/data-access-grpc.json"},
		{"schemas/data-access.schema.json", "schemas/examples/data-access-temporal.json"},
		{"schemas/procedure-candidate.schema.json", "schemas/examples/procedure-candidate.json"},
		{"schemas/task-case.schema.json", "examples/banking/tests/execution-cases.json"},
		{"schemas/learning-metrics.schema.json", "schemas/examples/learning-metrics.json"},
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
		{"flag with reason", ev("human.flagged", `"flag_reason":"re_ask"`), true},
		{"flag without reason", ev("human.flagged", ""), false},
		{"flag unknown reason", ev("human.flagged", `"flag_reason":"angry"`), false},
		{"reason on correction", ev("human.corrected", `"flag_reason":"frustration"`), false},
		{"flag with text", ev("human.flagged", `"flag_reason":"frustration","correction_text":"x"`), false},
		{"flag with ref", ev("human.flagged", `"flag_reason":"knowledge_wrong","knowledge_refs":[`+ref+`]`), false},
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
	retire := curator.ProposalDecision{SchemaVersion: curator.SchemaVersion, Decision: curator.DecisionRetire, Method: "retire", Summary: "retire notes/a.md (stale)", Risk: "medium",
		BaseSHA: "sha", BaseTreeDigest: "tree", EvaluationIntent: curator.EvaluationIntent{Queries: []string{"payment limit"}},
		Edits:      []curator.Edit{{Path: "notes/a.md", Old: "o", New: "n"}},
		Claims:     []curator.Claim{{Claim: "Retire notes/a.md because stale.", EvidenceIDs: []string{"pinned-tree"}, ID: "retire", Subject: "notes/a.md", Predicate: "retired-because", Value: "stale", Scope: "workspace"}},
		Operations: []curator.Operation{{Kind: "replace", Path: "notes/a.md", Bytes: 1, ClaimIDs: []string{"retire"}}}}
	for name, d := range map[string]curator.ProposalDecision{"update": update, "abstention": abstain, "retire": retire} {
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
		maps.Copy(forged, valid)
		forged[field] = "x"
		if err := schema.Validate(forged); err == nil {
			t.Errorf("a submission naming %q was valid", field)
		}
	}
	tooLong := map[string]any{}
	maps.Copy(tooLong, valid)
	tooLong["observation"] = strings.Repeat("a", 4097)
	if err := schema.Validate(tooLong); err == nil {
		t.Error("an oversize observation was valid")
	}
}

// Test32SchemaAgreesWithTheValidator: for structural mutations of the shipped
// examples the published JSON schema and the Go validator give the same
// verdict, so the contract does not drift from the implementation. The
// validator also checks what a schema cannot (registry, bundle uniqueness,
// dates, content scanning), which is tested in its own package.
func Test32SchemaAgreesWithTheValidator(t *testing.T) {
	root := repoRoot(t)
	schema := compileSchema(t, root, "schemas/data-access.schema.json")
	load := func(name string) map[string]any {
		return mustDecode(t, filepath.Join(root, "schemas/examples/"+name)).(map[string]any)
	}
	set := func(path string, value any) func(map[string]any) {
		return func(doc map[string]any) {
			parts := strings.Split(path, ".")
			node := doc
			for _, p := range parts[:len(parts)-1] {
				node = node[p].(map[string]any)
			}
			if value == nil {
				delete(node, parts[len(parts)-1])
				return
			}
			node[parts[len(parts)-1]] = value
		}
	}
	pol := dataaccess.Policy{Now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	cases := []struct {
		name    string
		example string
		mutate  func(map[string]any)
		valid   bool
	}{
		{"kafka as shipped", "data-access-kafka.json", func(map[string]any) {}, true},
		{"grpc as shipped", "data-access-grpc.json", func(map[string]any) {}, true},
		{"temporal as shipped", "data-access-temporal.json", func(map[string]any) {}, true},
		{"unknown field", "data-access-kafka.json", set("cache_ttl", 60), false},
		{"unknown access field", "data-access-kafka.json", set("access.retries", 3), false},
		{"unknown provider", "data-access-kafka.json", set("provider", "mongodb"), false},
		{"write mode", "data-access-kafka.json", set("access.mode", "read-write"), false},
		{"missing mode", "data-access-kafka.json", set("access.mode", nil), false},
		{"missing owner", "data-access-kafka.json", set("owner", nil), false},
		{"missing auth ref", "data-access-kafka.json", set("access.auth_ref", nil), false},
		{"credential reference", "data-access-kafka.json", set("access.auth_ref", "env:KAFKA_PASSWORD"), false},
		{"url as connection", "data-access-kafka.json", set("source_ref.connection_id", "https://broker.internal"), false},
		{"wildcard resource", "data-access-kafka.json", set("source_ref.resource_id", "movement.*"), false},
		{"caching strategy", "data-access-kafka.json", set("freshness.strategy", "cache"), false},
		{"restricted", "data-access-kafka.json", set("classification", "restricted"), false},
		{"team scope", "data-access-kafka.json", set("scope", "team"), false},
		{"other tool", "data-access-kafka.json", set("access.tool", "kafka.produce"), false},
		{"another providers tool", "data-access-kafka.json", set("access.tool", "grpc.call"), false},
		{"write permission", "data-access-kafka.json", set("access.required_permissions", []any{"topic-write"}), false},
		{"no permissions", "data-access-kafka.json", set("access.required_permissions", []any{}), false},
		{"unknown check", "data-access-kafka.json", set("validation.checks", []any{"deep-scan"}), false},
		{"kafka without schema check", "data-access-kafka.json", set("validation.checks", []any{"result-shape"}), false},
		{"grpc without operation", "data-access-grpc.json", set("access.operation", nil), false},
		{"grpc delete operation", "data-access-grpc.json", set("access.operation", "acme.ledger.v1.Ledger/DeleteEntry"), true},
		{"grpc malformed operation", "data-access-grpc.json", set("access.operation", "GetEntry"), false},
		{"temporal without operation", "data-access-temporal.json", set("access.operation", nil), false},
		{"open parameter object", "data-access-kafka.json", set("access.parameter_schema.additionalProperties", true), false},
		{"parameter ref", "data-access-kafka.json", set("access.parameter_schema.properties.event_id", map[string]any{"$ref": "#/x"}), false},
		{"parameter default", "data-access-kafka.json", set("access.parameter_schema.properties.event_id", map[string]any{"type": "string", "default": "abc"}), false},
		{"parameter pattern", "data-access-kafka.json", set("access.parameter_schema.properties.event_id", map[string]any{"type": "string", "pattern": ".*"}), false},
		{"parameter named sql", "data-access-kafka.json", set("access.parameter_schema.properties", map[string]any{"sql": map[string]any{"type": "string"}}), false},
		{"unbounded array parameter", "data-access-kafka.json", set("access.parameter_schema.properties.event_id", map[string]any{"type": "array", "items": map[string]any{"type": "string"}}), false},
		{"real example value", "data-access-kafka.json", set("examples", []any{map[string]any{"name": "x", "parameters": map[string]any{"event_id": "7f3a9c1e"}}}), false},
		{"bad date", "data-access-kafka.json", set("review_due", "soon"), false},
		{"future schema version", "data-access-kafka.json", set("schema_version", 2), false},
		{"duplicate source id", "data-access-kafka.json", set("sources", []any{"a", "a"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := load(tc.example)
			tc.mutate(doc)
			got := schema.Validate(doc) == nil
			// The one case where the schema is intentionally narrower than the
			// validator is a destructive verb inside a well-formed gRPC method:
			// a schema cannot read the word, the validator can.
			wantSchema := tc.valid
			if got != wantSchema {
				t.Errorf("schema valid = %t, want %t", got, wantSchema)
			}
			contract, findings := dataaccess.Parse(doc)
			if len(findings) == 0 {
				findings = dataaccess.Validator{}.Validate(contract, nil, pol)
			}
			valid := len(dataaccess.Errors(findings)) == 0
			wantValidator := tc.valid
			if tc.name == "grpc delete operation" {
				wantValidator = false
			}
			if valid != wantValidator {
				t.Errorf("validator valid = %t, want %t (%v)", valid, wantValidator, findings)
			}
		})
	}
}
