package skills_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

func TestBankingSkillIsValidAndNotExecuted(t *testing.T) {
	marker := "/tmp/akf-banking-skill-executed"
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	loaded, err := skills.LoadTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("skills = %d", len(loaded))
	}
	skill := loaded[0]
	if !skill.Valid() {
		t.Fatalf("diagnostics: %+v", skill.Diagnostics)
	}
	if skill.Name != "movement-event-dedupe" {
		t.Fatalf("name = %s", skill.Name)
	}
	if skill.Metadata["author"] != "banking-demo" {
		t.Fatalf("metadata = %+v", skill.Metadata)
	}
	if len(skill.Scripts) != 1 || skill.Scripts[0].Path != "scripts/noop.sh" || skill.Scripts[0].Digest == "" {
		t.Fatalf("scripts = %+v", skill.Scripts)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("skill script was executed")
	}
}

func TestRejectsBadNameEscapeAndRunsNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Bad_Name")
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	if err := os.WriteFile(filepath.Join(dir, "scripts", "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: Bad_Name\ndescription: no\n---\n\nSee [/etc/passwd](/etc/passwd) and [escape](../../outside.md).\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	skill, err := skills.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if skill.Valid() {
		t.Fatal("invalid skill accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("script ran during validation")
	}
	joined := diagnostics(skill)
	if !strings.Contains(joined, "name") || !strings.Contains(joined, "/etc/passwd") || !strings.Contains(joined, "escapes") {
		t.Fatalf("diagnostics = %s", joined)
	}
}

// The path check reads every link form, and the ones shown in code too.
func TestRejectsAnEscapeInEveryLinkForm(t *testing.T) {
	for _, link := range []string{"[limits][l]\n\n[l]: ../../limits.md", "[limits](<../../limits.md>)", "[limits](..\\/../limits.md)", "`[limits](../../limits.md)`"} {
		dir := filepath.Join(t.TempDir(), "good")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: good\ndescription: Do it. Use when asked.\n---\n\nSee "+link+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		skill, err := skills.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if skill.Valid() || !strings.Contains(diagnostics(skill), "escapes") {
			t.Errorf("%q: valid %v: %s", link, skill.Valid(), diagnostics(skill))
		}
	}
}

func diagnostics(skill *skills.Skill) string {
	out := ""
	var outSb76 strings.Builder
	for _, d := range skill.Diagnostics {
		outSb76.WriteString(d.Message + "\n")
	}
	out += outSb76.String()
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// A SKILL.md or bundled file over the read limit is an error diagnostic, not a
// silently truncated read.
func TestOversizedFilesAreErrorsNotTruncatedReads(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "big-skill")
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: big-skill\ndescription: A skill with an oversized script.\n---\n\nRead scripts/big.sh.\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "big.sh"), []byte(strings.Repeat("#", skills.MaxFileBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	skill, err := skills.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if skill.Valid() || len(skill.Scripts) != 0 || !strings.Contains(diagnostics(skill), "larger than") {
		t.Fatalf("oversized script: valid=%v scripts=%v diags=%s", skill.Valid(), skill.Scripts, diagnostics(skill))
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body+strings.Repeat("x", skills.MaxFileBytes)), 0o644); err != nil {
		t.Fatal(err)
	}
	skill, err = skills.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if skill.Valid() || skill.Name != "" || !strings.Contains(diagnostics(skill), "larger than") {
		t.Fatalf("oversized SKILL.md: valid=%v name=%q diags=%s", skill.Valid(), skill.Name, diagnostics(skill))
	}
}

// LoadTree skips dot-prefixed directories, as okf.Load does, so a SKILL.md
// under .archive or .github is never indexed or served.
func TestLoadTreeSkipsDotDirectories(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".root-may-be-dotted")
	write := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\nname: " + name + "\ndescription: A skill.\n---\n\nSteps.\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "skills", "kept"), "kept")
	write(filepath.Join(root, ".archive", "old"), "old")
	write(filepath.Join(root, ".github", "skills", "ci"), "ci")
	write(filepath.Join(root, "skills", ".hidden"), "hidden")
	loaded, err := skills.LoadTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Name != "kept" {
		names := []string{}
		for _, s := range loaded {
			names = append(names, s.Name)
		}
		t.Fatalf("loaded %v, want only kept", names)
	}
}
