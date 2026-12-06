package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRoot()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestImportThenValidate(t *testing.T) {
	base := t.TempDir()
	in := filepath.Join(base, "wiki")
	out := filepath.Join(base, "knowledge")
	files := map[string]string{
		"limits.html": "<html><head><title>Limits</title></head><body><h1>Limits</h1><p>The daily limit is 500.</p><script>x()</script></body></html>",
		"guide.md":    "# Guide\n\nSettle nightly.\n",
		"notes.txt":   "plain notes\n",
		"logo.png":    "\x89PNG",
	}
	for name, body := range files {
		if err := os.MkdirAll(in, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(in, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	text, err := runCLI(t, "import", in, "--out", out, "--owner", "docs-team", "--dry-run", "--format", "json")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, text)
	}
	var rep struct {
		Imported int `json:"imported"`
		Skips    []struct {
			Source string `json:"source"`
			Reason string `json:"reason"`
		} `json:"skips"`
		Valid   bool `json:"valid"`
		Written bool `json:"written"`
	}
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("json: %v\n%s", err, text)
	}
	if rep.Imported != 3 || !rep.Valid || rep.Written || len(rep.Skips) != 1 || rep.Skips[0].Reason != "unsupported-format" {
		t.Fatalf("dry run report: %+v", rep)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("dry run wrote the output directory")
	}

	text, err = runCLI(t, "import", in, "--out", out, "--owner", "docs-team")
	if err != nil {
		t.Fatalf("import: %v\n%s", err, text)
	}
	if !strings.Contains(text, "create imported/wiki/limits.md") {
		t.Fatalf("text report: %s", text)
	}
	text, err = runCLI(t, "validate", out)
	if err != nil {
		t.Fatalf("validate rejected the imported bundle: %v\n%s", err, text)
	}
	if !strings.Contains(text, "valid: 3 concepts") {
		t.Fatalf("validate: %s", text)
	}

	// Without an owner nothing is written and the command fails.
	other := filepath.Join(base, "other")
	if text, err := runCLI(t, "import", in, "--out", other); err == nil || !strings.Contains(text, "owner-missing") {
		t.Fatalf("missing owner: %v\n%s", err, text)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("invalid import wrote files")
	}
}
