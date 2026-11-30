package schemas_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
)

// 35-C: the published schema and the Go loader give the same verdict on the
// structural mistakes that matter: an unknown field (a golden answer smuggled
// into a case), a bad split, an unknown check, and a missing field.
func Test35CTaskCaseSchemaAgreesWithTheLoader(t *testing.T) {
	root := repoRoot(t)
	schema := compileSchema(t, root, "schemas/task-case.schema.json")
	raw, err := os.ReadFile(filepath.Join(root, "examples/banking/tests/execution-cases.json")) // #nosec G304 -- repository fixture
	if err != nil {
		t.Fatal(err)
	}
	mutations := map[string]func(doc map[string]any){
		"unchanged":          func(map[string]any) {},
		"unknown case field": func(d map[string]any) { first(d)["golden_answer"] = "eventId" },
		"unknown doc field":  func(d map[string]any) { d["hidden_cases"] = []any{} },
		"bad split":          func(d map[string]any) { first(d)["split"] = "test" },
		"bad task kind":      func(d map[string]any) { first(d)["task_kind"] = "anything" },
		"unknown check":      func(d map[string]any) { first(d)["success_checks"] = []any{map[string]any{"id": "llm-judge"}} },
		"missing prompt":     func(d map[string]any) { delete(first(d), "task_prompt") },
		"max steps":          func(d map[string]any) { first(d)["max_steps"] = 99 },
		"bad ref":            func(d map[string]any) { first(d)["expected_knowledge_refs"] = []any{"https://example.com/x"} },
		"bad schema version": func(d map[string]any) { d["schema_version"] = 2 },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			mutate(doc)
			mutated, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			var generic any
			if err := json.Unmarshal(mutated, &generic); err != nil {
				t.Fatal(err)
			}
			schemaOK := schema.Validate(generic) == nil
			_, loadErr := replay.ParseDataset(mutated)
			if schemaOK != (loadErr == nil) {
				t.Fatalf("schema ok=%t, loader error=%v", schemaOK, loadErr)
			}
			if (name == "unchanged") != schemaOK {
				t.Fatalf("expected ok=%t", name == "unchanged")
			}
		})
	}
}

func first(doc map[string]any) map[string]any {
	return doc["cases"].([]any)[0].(map[string]any)
}
