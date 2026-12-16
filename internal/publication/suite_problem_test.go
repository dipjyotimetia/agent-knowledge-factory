package publication

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
)

func TestSuiteProblemNamesTheCauseNotTheBytes(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.json")
	_, err := evaluations.Load(missing)
	if got := suiteProblem(err); got != "file not found" {
		t.Fatalf("missing file: %q", got)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"case": "do-not-echo-me"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = evaluations.Load(bad)
	if got := suiteProblem(err); got != "not a JSON array of cases" || strings.Contains(got, "do-not-echo") {
		t.Fatalf("bad json: %q", got)
	}
	short := filepath.Join(dir, "short.json")
	if err := os.WriteFile(short, []byte(`[{"id":"a","kind":"documentation-gap","retrieval_query":"q","answer":"x","critical":true}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = evaluations.Load(short)
	if got := suiteProblem(err); !strings.Contains(got, "want at least") {
		t.Fatalf("short suite: %q", got)
	}
	if got := suiteProblem(fmt.Errorf("wrapped: %w", fs.ErrNotExist)); got != "file not found" {
		t.Fatalf("wrapped: %q", got)
	}
}
