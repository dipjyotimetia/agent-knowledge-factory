package curator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

func conceptPage() string {
	return "---\ntype: Reference\ntitle: Payment limits\ndescription: The 2024 limit.\nstatus: stable\nx-akf-owner: payments\n---\n\nA payment above the limit is rejected.\n"
}

// A page saved with a byte order mark is read through the shared frontmatter
// reader everywhere the curator looks at frontmatter, and offsets stay offsets
// into the stored bytes.
func TestFrontmatterWithByteOrderMark(t *testing.T) {
	doc := "\xef\xbb\xbf" + conceptPage()
	if got := frontScalar(doc, "title"); got != "Payment limits" {
		t.Fatalf("title = %q", got)
	}
	if got := frontmatter(doc)["x-akf-owner"]; got != "payments" {
		t.Fatalf("owner = %q", got)
	}
	at := strings.Index(doc, "status: stable")
	if !frontSentences(doc, "status: stable\n", at)["status: stable"] {
		t.Fatal("a frontmatter line was not recognised at its stored offset")
	}
	body := strings.Index(doc, "A payment above")
	if len(frontSentences(doc, "A payment above the limit is rejected.\n", body)) != 0 {
		t.Fatal("a body line was treated as frontmatter")
	}
}

func skillPage() string {
	return "---\nname: payment-retry\ndescription: Retry a payment after a transient failure.\n---\n\n# Steps\n\n1. Read the receipt.\n"
}

func TestRetireTombstonesAndDoesNotDelete(t *testing.T) {
	when := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	files := map[string]string{
		"payments/limits.md":                  conceptPage(),
		"payments/limits-2024.md":             conceptPage(),
		"skills/payment-retry/SKILL.md":       skillPage(),
		"skills/payment-retry/scripts/run.sh": "#!/bin/sh\necho no\n",
	}
	dec, v := BuildRetire(files, RetireSpec{
		Path: "payments/limits.md", Reason: RetireStale, LastVerified: when, Query: "payment limit",
	})
	if v != nil {
		t.Fatal(v)
	}
	if dec.Decision != DecisionRetire || len(dec.Edits) != 1 || dec.Edits[0].Old == "" || dec.Edits[0].New == "" {
		t.Fatalf("decision = %+v", dec)
	}
	if _, ok := files["payments/limits.md"]; !ok {
		t.Fatal("retire deleted the source file from the pinned tree")
	}
	body := dec.Edits[0].New
	for _, want := range []string{"status: deprecated", "x-akf-retire-reason: stale", "2026-12-02T09:00:00Z", "Evaluation query: payment limit", "It is not served"} {
		if !strings.Contains(body, want) {
			t.Fatalf("tombstone missing %q\n%s", want, body)
		}
	}
	if err := Validate(Request{Files: files}, dec.Proposal()); err != nil {
		t.Fatal(err)
	}
	if SignOffRequired(dec.Proposal()) {
		t.Fatal("a domain page retire must stay eligible for the non-skill gate")
	}

	skill, v := BuildRetire(files, RetireSpec{
		Path: "skills/payment-retry/SKILL.md", Reason: RetireLowValue, LastVerified: when, Query: "payment retry",
	})
	if v != nil {
		t.Fatal(v)
	}
	if !strings.Contains(skill.Edits[0].New, "x-akf-status: retired") || !SignOffRequired(skill.Proposal()) {
		t.Fatal("a skill retire must be marked and must require human sign-off")
	}
	if strings.Contains(skill.Edits[0].New, "#!/bin/sh") {
		t.Fatal("skill tombstone copied a script")
	}

	replaced, v := BuildRetire(files, RetireSpec{
		Path: "payments/limits.md", Reason: RetireSuperseded, SupersededBy: "payments/limits-2024.md",
		LastVerified: when, Query: "payment limit",
	})
	if v != nil || !strings.Contains(replaced.Edits[0].New, "superseded_by:") {
		t.Fatalf("supersede = %v %s", v, replaced.Edits)
	}
	if _, v := BuildRetire(files, RetireSpec{Path: "payments/limits.md", Reason: "bored", LastVerified: when, Query: "q"}); v == nil {
		t.Fatal("unknown reason accepted")
	}
	if _, v := BuildRetire(files, RetireSpec{Path: "payments/missing.md", Reason: RetireStale, LastVerified: when, Query: "q"}); v == nil {
		t.Fatal("missing path accepted")
	}
}

func TestTombstoneStillParses(t *testing.T) {
	when := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	files := map[string]string{
		"payments/limits.md":            conceptPage(),
		"skills/payment-retry/SKILL.md": skillPage(),
	}
	page, v := BuildRetire(files, RetireSpec{Path: "payments/limits.md", Reason: RetireStale, LastVerified: when, Query: "payment limit"})
	if v != nil {
		t.Fatal(v)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "payments"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "payments/limits.md"), []byte(page.Edits[0].New), 0o644); err != nil {
		t.Fatal(err)
	}
	bundle, err := okf.Load(root, okf.Options{Now: when})
	if err != nil || !bundle.Conformant() {
		t.Fatalf("concept tombstone: %v conformant=%v %+v", err, bundle != nil && bundle.Conformant(), bundle)
	}
	var found bool
	for _, c := range bundle.Concepts {
		if c.Path == "payments/limits.md" {
			found = true
			if c.Status != "deprecated" {
				t.Fatalf("status = %s", c.Status)
			}
		}
	}
	if !found {
		t.Fatal("tombstone concept was not loaded")
	}

	skill, v := BuildRetire(files, RetireSpec{Path: "skills/payment-retry/SKILL.md", Reason: RetireLowValue, LastVerified: when, Query: "payment retry"})
	if v != nil {
		t.Fatal(v)
	}
	dir := filepath.Join(root, "skills", "payment-retry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skill.Edits[0].New), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := skills.Load(dir)
	if err != nil || !loaded.Valid() {
		t.Fatalf("skill tombstone: %v %+v", err, loaded)
	}
	if loaded.Metadata["x-akf-status"] != "retired" {
		t.Fatalf("metadata = %v", loaded.Metadata)
	}
}

func TestQualityGateRefusesHoarding(t *testing.T) {
	files := map[string]string{"notes/a.md": "The limit is 10.\n"}
	dup := Proposal{Decision: DecisionCreateSkill, Edits: []Edit{{Path: "skills/copy/SKILL.md", New: "The limit is 10.\n"}}}
	if got := Screen(files, dup, 0); got.Decision != DecisionNoChange || !strings.Contains(strings.Join(got.Conflicts, " "), ReasonDuplicate) {
		t.Fatalf("duplicate = %+v", got)
	}
	tiny := Proposal{Decision: DecisionCreateSkill, Edits: []Edit{{Path: "skills/tiny/SKILL.md", New: "too small"}}}
	if got := Screen(files, tiny, 0); got.Decision != DecisionNoChange || !strings.Contains(strings.Join(got.Conflicts, " "), ReasonLowValue) {
		t.Fatalf("tiny = %+v", got)
	}
	fix := Proposal{Decision: DecisionUpdate, Edits: []Edit{{Path: "notes/a.md", Old: "The limit is 10.\n", New: "The limit is 25.\n"}}}
	if got := Screen(files, fix, 0); got.Decision != DecisionUpdate {
		t.Fatalf("a real correction was dropped: %+v", got)
	}
	retire := Proposal{Decision: DecisionRetire, Edits: []Edit{{Path: "notes/a.md", Old: "a", New: "b"}}}
	if got := Screen(files, retire, 0); got.Decision != DecisionRetire {
		t.Fatal("quality gate blocked a retire")
	}
}

func TestSignOffKeepsScripts(t *testing.T) {
	page := Proposal{Decision: DecisionUpdate, Edits: []Edit{{Path: "notes/a.md", Old: "a", New: "b"}}}
	if SignOffRequired(page) {
		t.Fatal("a markdown note required sign-off")
	}
	script := Proposal{Decision: DecisionUpdate, Edits: []Edit{{Path: "notes/a.md", Old: "a", New: "#!/bin/sh\necho hi\n"}}}
	if !SignOffRequired(script) {
		t.Fatal("a shebang was treated as ordinary memory")
	}
	for _, p := range []string{".github/CODEOWNERS", ".github/workflows/ci.yml", ".github/pull_request_template.md", "CODEOWNERS", "Makefile", "Dockerfile", "cmd/main.go", "web/app.ts", "notes/run.sh", "notes/data.json", "notes/noext", "AGENTS.md"} {
		if !SignOffRequired(Proposal{Decision: DecisionUpdate, TargetPaths: []string{p}}) {
			t.Fatalf("%s was auto-mergeable", p)
		}
	}
	nested := Proposal{Decision: DecisionUpdate, TargetPaths: []string{"skills/payment-retry/references/topic.md"}}
	if !SignOffRequired(nested) {
		t.Fatal("a path under skills was auto-mergeable")
	}
}
