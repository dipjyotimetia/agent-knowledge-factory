package okf_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

func TestBankingFixture(t *testing.T) {
	bundle, err := okf.Load(filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge"), okf.Options{
		Now: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Conformant() {
		t.Fatalf("diagnostics: %+v", bundle.Diagnostics)
	}
	if bundle.Version != "0.3" || bundle.URIPrefix != "kb://banking" {
		t.Fatalf("bundle meta version=%s prefix=%s", bundle.Version, bundle.URIPrefix)
	}
	lifecycle := concept(t, bundle, "events/movement-lifecycle")
	if lifecycle.TrustTier != "human-reviewed" {
		t.Fatalf("trust = %s", lifecycle.TrustTier)
	}
	if !lifecycle.Stale {
		t.Fatal("stale_after in the past was treated as fresh")
	}
	if !strings.Contains(lifecycle.Body, "deduplicate by `movementId`") {
		t.Fatal("fixture lost the intentional stale dedupe rule")
	}
	if lifecycle.Extensions["x-akf-owner"] != "banking-demo" {
		t.Fatalf("extension dropped: %+v", lifecycle.Extensions)
	}
	draft := concept(t, bundle, "events/draft-note")
	if draft.Status != "draft" {
		t.Fatalf("draft status = %s", draft.Status)
	}
	legacy := concept(t, bundle, "events/legacy-json-wire")
	if legacy.Status != "deprecated" || legacy.SupersededBy != "/events/avro-runtime.md" {
		t.Fatalf("legacy = %+v", legacy)
	}
	for _, c := range bundle.Concepts {
		if c.Path == "index.md" || c.Path == "log.md" {
			t.Fatalf("reserved file indexed as concept %s", c.Path)
		}
	}
}

func TestMalformedBundleRejected(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "broken.md"), "---\ntype: [Note\n---\n\nnope\n")
	mustWrite(t, filepath.Join(root, "dup.md"), "---\ntype: Note\ntype: Other\n---\n\n\n")
	mustWrite(t, filepath.Join(root, "open.md"), "---\ntype: Note\n\nno closing fence\n")
	sub := filepath.Join(root, "nested")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sub, "index.md"), "---\ntitle: no\n---\n\n# Nested\n")
	mustWrite(t, filepath.Join(root, "log.md"), "---\ntitle: log\n---\n\n# Log\n")
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Conformant() {
		t.Fatal("malformed bundle was accepted")
	}
}

func TestTrustStaleAndUnknownStatus(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "index.md"), "---\nokf_version: \"0.3\"\n---\n\n# Index\n")
	mustWrite(t, filepath.Join(root, "old-review.md"), `---
type: Note
title: Old review
generated: { by: "agent/rewriter", at: "2026-06-20T00:00:00Z" }
verified: { by: "human:ada", at: "2026-06-01T00:00:00Z" }
status: archived
stale_after: "not-a-date"
---

Body.
`)
	mustWrite(t, filepath.Join(root, "machine.md"), `---
type: Note
generated: { by: "agent/rewriter", at: "2026-06-20T00:00:00Z" }
verified:
  - { by: "process:nightly", at: "2026-06-21T00:00:00Z" }
---

Body.
`)
	mustWrite(t, filepath.Join(root, "compute.md"), `---
type: Attested Computation
title: Missing runtime
---

# Computation

`+"```"+`
select 1
`+"```"+`
`)
	bundle, err := okf.Load(root, okf.Options{Now: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Conformant() {
		t.Fatalf("unexpected errors: %+v", bundle.Diagnostics)
	}
	old := concept(t, bundle, "old-review")
	if old.TrustTier != "unverified" || !old.StatusUnknown || !old.StaleMalformed {
		t.Fatalf("old-review = trust %s unknown %v staleMalformed %v", old.TrustTier, old.StatusUnknown, old.StaleMalformed)
	}
	if concept(t, bundle, "machine").TrustTier != "machine-confirmed" {
		t.Fatal("process verification was not machine-confirmed")
	}
	compute := concept(t, bundle, "compute")
	if compute.Attestable {
		t.Fatal("computation without runtime was attestable")
	}
}

func TestSymlinkEscapeIsNotRead(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := "SECRET_OUTSIDE_BUNDLE"
	mustWrite(t, filepath.Join(outside, "secret.md"), "---\ntype: Note\n---\n\n"+secret+"\n")
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(root, "leak.md")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "ok.md"), "---\ntype: Note\ntitle: Inside\n---\n\ninside\n")
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Conformant() {
		t.Fatal("escaping symlink was accepted")
	}
	for _, c := range bundle.Concepts {
		if strings.Contains(c.Body, secret) {
			t.Fatal("symlink target was read")
		}
	}
}

// Frontmatter whose closing delimiter is the last line, with no newline, is
// closed. Headings need horizontal space after the marks and are not read from
// fenced code.
func TestFrontmatterAtEOFAndHeadingEdges(t *testing.T) {
	now := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	c, diags, ok := okf.ParseConcept("a.md", []byte("---\ntype: concept\ntitle: A\n---"), now)
	for _, d := range diags {
		if d.Severity == okf.SeverityError {
			t.Fatalf("diagnostic: %v", d)
		}
	}
	if !ok || c.Title != "A" {
		t.Fatalf("concept not read: %+v %v", c, ok)
	}
	body := "---\ntype: concept\ntitle: B\n---\n#\nfoo\n\n# Real\n\n```sh\n# shell comment\n~~~\n# still code\n```\n"
	c, _, ok = okf.ParseConcept("b.md", []byte(body), now)
	if !ok || strings.Join(c.Headings, "|") != "Real" {
		t.Fatalf("headings = %q", c.Headings)
	}
}

// A concept saved with a UTF-8 byte order mark, or with blank lines before its
// frontmatter, is still a concept: it must not leave the release silently.
func TestBOMAndLeadingBlankLinesKeepTheConcept(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "index.md"), "\ufeff---\nokf_version: \"0.3\"\n---\n\n# Index\n")
	mustWrite(t, filepath.Join(root, "bom.md"), "\ufeff---\ntype: Note\ntitle: With BOM\n---\n\nBody.\n")
	mustWrite(t, filepath.Join(root, "blank.md"), "\n\n---\ntype: Note\ntitle: With blank lines\n---\n\nBody.\n")
	mustWrite(t, filepath.Join(root, "README.md"), "\ufeff# Readme\n\nNot a concept.\n")
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Conformant() {
		t.Fatalf("unexpected errors: %+v", bundle.Diagnostics)
	}
	if c := concept(t, bundle, "bom"); c.Title != "With BOM" || strings.HasPrefix(c.Body, "\ufeff") {
		t.Fatalf("bom concept: %+v", c)
	}
	if c := concept(t, bundle, "blank"); c.Title != "With blank lines" {
		t.Fatalf("blank concept: %+v", c)
	}
	if bundle.Version != "0.3" {
		t.Fatalf("index frontmatter with BOM not read: %q", bundle.Version)
	}
	if len(bundle.Concepts) != 2 {
		t.Fatalf("concepts %d, want 2", len(bundle.Concepts))
	}
}

// A note that starts with blank lines and a "---" horizontal rule that is
// never closed has no frontmatter: it is a warning, not an unclosed block that
// fails the bundle. At byte 0 an unclosed delimiter is still an error.
func TestLeadingRuleAfterBlankLinesIsNotFrontmatter(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "index.md"), "---\nokf_version: \"0.3\"\n---\n\n# Index\n")
	mustWrite(t, filepath.Join(root, "notes.md"), "\n\n---\n\nSome notes under a rule.\n")
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Conformant() {
		t.Fatalf("a leading rule failed the bundle: %+v", bundle.Diagnostics)
	}
	warned := false
	for _, d := range bundle.Diagnostics {
		warned = warned || (d.Path == "notes.md" && d.Severity == okf.SeverityWarning)
	}
	if !warned {
		t.Fatalf("no warning for the untyped note: %+v", bundle.Diagnostics)
	}
	mustWrite(t, filepath.Join(root, "broken.md"), "---\ntype: Note\n\nNever closed.\n")
	bundle, err = okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Conformant() {
		t.Fatal("an unclosed block at byte 0 was accepted")
	}
}

func concept(t *testing.T, bundle *okf.Bundle, id string) okf.Concept {
	t.Helper()
	for _, c := range bundle.Concepts {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("missing concept %s", id)
	return okf.Concept{}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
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

// A file over the read limit is an error, not a silently truncated read that
// validates as if the prefix were the whole file.
func TestOversizedFileIsAnErrorNotATruncatedRead(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "ok.md"), "---\ntype: Note\ntitle: Inside\n---\n\ninside\n")
	mustWrite(t, filepath.Join(root, "big.md"), "---\ntype: Note\ntitle: Big\n---\n\n"+strings.Repeat("a", okf.MaxFileBytes))
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Conformant() {
		t.Fatal("an oversized file was accepted")
	}
	found := false
	for _, d := range bundle.Diagnostics {
		found = found || (d.Path == "big.md" && d.Severity == okf.SeverityError && strings.Contains(d.Message, "larger than"))
	}
	for _, c := range bundle.Concepts {
		if c.Title == "Big" {
			t.Fatal("the truncated file was read as a concept")
		}
	}
	if !found {
		t.Fatalf("diagnostics = %v", bundle.Diagnostics)
	}
}

// x-akf-aliases is a bounded list of single-line names. Duplicates and the
// title are dropped; anything else is an error, so an alias is never indexed
// half-read.
func TestAliases(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "index.md"), "---\nokf_version: \"0.3\"\n---\n\n# Index\n")
	mustWrite(t, filepath.Join(root, "npp.md"), `---
type: Note
title: New Payments Platform
x-akf-aliases: [NPP, " npp ", "Osko rail", "New Payments Platform"]
---

Body.
`)
	mustWrite(t, filepath.Join(root, "plain.md"), "---\ntype: Note\ntitle: Plain\n---\n\nBody.\n")
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !bundle.Conformant() {
		t.Fatalf("unexpected errors: %+v", bundle.Diagnostics)
	}
	if got := strings.Join(concept(t, bundle, "npp").Aliases, "|"); got != "NPP|Osko rail" {
		t.Fatalf("aliases %q", got)
	}
	if concept(t, bundle, "plain").Aliases != nil {
		t.Fatal("aliases without the key")
	}
	long := strings.Repeat("x", okf.MaxAliasLength+1)
	many := "[" + strings.Repeat("a, ", okf.MaxAliases) + "b]"
	for name, value := range map[string]string{
		"scalar": "NPP", "mapping": "{a: b}", "number": "[1]", "empty": `[""]`, "long": "[" + long + "]",
		"many": many, "control": `["a\tb"]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "index.md"), "---\nokf_version: \"0.3\"\n---\n\n# Index\n")
			mustWrite(t, filepath.Join(dir, "bad.md"), "---\ntype: Note\ntitle: Bad\nx-akf-aliases: "+value+"\n---\n\nBody.\n")
			b, err := okf.Load(dir, okf.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if b.Conformant() || concept(t, b, "bad").Aliases != nil {
				t.Fatalf("%s accepted: %+v", value, b.Diagnostics)
			}
		})
	}
}
