package showcase

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(rel))) // #nosec G304 -- committed repository file
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return string(raw)
}

// 38-H: the documents name the command that is implemented, the report files it
// writes, the test it runs and the synthetic label, and no document describes a
// command that does not exist. CI runs the same command and archives the same
// report.
func Test38HDocumentationNamesTheImplementedCommand(t *testing.T) {
	makefile := repoFile(t, "Makefile")
	for _, want := range []string{"demo-v2:", "Test38ADemoV2SixScenarios", "internal/demo/cmd/democheck", "go-test.json"} {
		if !strings.Contains(makefile, want) {
			t.Errorf("the Makefile lacks %q", want)
		}
	}
	docs := map[string][]string{
		"docs/runbooks/banking-showcase.md": {"make demo-v2", "demo-report.json", "demo-report.md", "Test38ADemoV2SixScenarios", "not a live LLM benchmark", "teardown.sql", "demo-v2-", "HumanMerge"},
		"examples/banking/README.md":        {"make demo-v2", "mermaid", "sequenceDiagram", "not a live LLM benchmark", "demo-report.json"},
		"README.md":                         {"make demo-v2", "not a live LLM benchmark"},
		"docs/operations-guide.md":          {"make demo-v2", "AKF_DEMO_KEEP", "no `kfactory demo` command"},
		"docs/architecture.md":              {"the banking showcase", "HumanMerge", "adr/0008"},
		"docs/security.md":                  {"the banking showcase", "showcase.Guard", "demo-v2-"},
		"docs/evaluation.md":                {"the banking showcase", "not a live LLM benchmark", "separate"},
		"docs/adr/0008-banking-showcase.md": {"make demo-v2", "HumanMerge", "no `kfactory demo` subcommand"},
		"docs/release-checklist.md":         {"[ ]", "make demo-v2", "No alternative publication pointer writes", "No candidate reads from public routes", "No scripts executed", "Fresh install", "Test38HDocumentationNamesTheImplementedCommand", "What this release does not verify"},
	}
	for path, wants := range docs {
		body := repoFile(t, path)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
		if strings.Contains(body, "kfactory demo banking") && path != "docs/adr/0008-banking-showcase.md" {
			t.Errorf("%s describes a kfactory demo command that does not exist", path)
		}
	}
	ci := repoFile(t, ".github/workflows/ci.yml")
	for _, want := range []string{"make demo-v2", "banking-showcase-report", "demo-out/demo-report.json", "TEMPORAL_ADDRESS", "pgvector/pgvector:pg19"} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci.yml lacks %q", want)
		}
	}
	start := strings.Index(ci, "  showcase:")
	if start < 0 {
		t.Fatal("ci.yml has no showcase job")
	}
	job := ci[start:]
	if next := strings.Index(job[len("  showcase:"):], "\n  "); next >= 0 {
		job = job[:len("  showcase:")+next]
	}
	if strings.Contains(job, "secrets.") {
		t.Error("the showcase job reads a secret")
	}
}

// 38-H: no claim of a live model result: the showcase documents say a pass is
// not evidence about a model, and the plan status names the limitations.
func Test38HNoDocumentClaimsALiveModelResult(t *testing.T) {
	for _, path := range []string{"docs/runbooks/banking-showcase.md", "examples/banking/README.md", "docs/evaluation.md"} {
		body := strings.ToLower(repoFile(t, path))
		for _, bad := range []string{"outperform", "state of the art", "production ready", "proves that agents", "demonstrates that the model"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains the claim %q", path, bad)
			}
		}
	}
	checklist := repoFile(t, "docs/release-checklist.md")
	if strings.Contains(checklist, "[x]") || strings.Contains(checklist, "[X]") {
		t.Error("the checklist is ticked by the author: only the release owner ticks a box")
	}
}
