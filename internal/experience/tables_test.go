package experience

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// tableOwnerAllow lists the only directories and files outside
// internal/experience whose non-test Go files may name the experience tables (ADR 0023 §4). Everything
// else reads through the functions in read.go and store.go.
var tableOwnerAllow = map[string]string{
	// Schema owner: role grants and the retention sweep that prunes every
	// tenant table.
	"internal/storage/postgres": "grants and retention",
	// Operator-only erasure scrubs rows in place and must name each table.
	"internal/erasure": "operator erasure",
	// Read-only metrics report: one statement joins run summaries with
	// candidate signals and feedback; splitting it would change the report.
	"internal/metrics/learning": "read-only metrics report",
	// Retention metric label values only; no SQL.
	"internal/metrics/telemetry": "metric labels",
	// One bounded statement (LIMIT 256) joins human corrections with their
	// feedback classification. Splitting it at the table boundary needs an
	// unbounded read of one side.
	"internal/learning/discovery/steering.go": "bounded corrections-feedback join",
}

var experienceTable = regexp.MustCompile(`\bexperience_(events|run_summaries|knowledge_links)\b`)

func TestOnlyExperienceNamesItsTables(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s: %v", root, err)
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if rel != "." && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			if rel == "internal/experience" {
				return filepath.SkipDir
			}
			if _, ok := tableOwnerAllow[rel]; ok {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		if _, ok := tableOwnerAllow[rel]; ok {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := experienceTable.Find(data); m != nil {
			t.Errorf("%s names %s: read it through internal/experience instead (ADR 0023 §4)", rel, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
