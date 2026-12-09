package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelLink(t *testing.T) {
	cases := []struct{ from, to, want string }{
		{"index.html", "assets/site.css", "assets/site.css"},
		{"docs/architecture.html", "assets/site.css", "../assets/site.css"},
		{"docs/runbooks/rollback.html", "docs/security.html", "../../docs/security.html"},
	}
	for _, c := range cases {
		if got := relLink(c.from, c.to); got != c.want {
			t.Errorf("relLink(%q, %q) = %q, want %q", c.from, c.to, got, c.want)
		}
	}
}

func TestRewrite(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"cmd/factoryd/main.go", "migrations/CLAUDE.md"} {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := &renderer{
		root:    root,
		known:   map[string]bool{"docs/security.md": true, "docs/adr/README.md": true, "README.md": true},
		repoURL: "https://github.com/o/r",
		branch:  "main",
	}
	p := &page{Src: "docs/architecture.md", Out: "docs/architecture.html"}
	cases := map[string]string{
		"security.md#secrets":       "../docs/security.html#secrets",
		"adr/":                      "../docs/adr/README.html",
		"../README.md#architecture": "../README.html#architecture",
		"../cmd/factoryd/main.go":   "https://github.com/o/r/blob/main/cmd/factoryd/main.go",
		"../migrations/":            "https://github.com/o/r/tree/main/migrations",
		"../migrations/CLAUDE.md":   "https://github.com/o/r/blob/main/migrations/CLAUDE.md",
		"https://example.com/x.md":  "https://example.com/x.md",
		"#local":                    "#local",
	}
	for in, want := range cases {
		if got := r.rewrite(p, "docs", in); got != want {
			t.Errorf("rewrite(%q) = %q, want %q", in, got, want)
		}
	}
	if len(r.unresolved) != 0 {
		t.Errorf("unexpected unresolved links: %v", r.unresolved)
	}
	r.rewrite(p, "docs", "missing.md")
	if len(r.unresolved) != 1 {
		t.Errorf("a link to a missing file was not reported")
	}
}

// TestBuildRepository renders the real documentation and fails on any link to
// a file that does not exist.
func TestBuildRepository(t *testing.T) {
	out := t.TempDir()
	if err := build(config{root: "..", out: out, repoURL: "https://github.com/o/r", branch: "main"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(out, "docs", "architecture.html"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, `href="security.md"`) || !strings.Contains(s, `class="lede"`) {
		t.Errorf("architecture page was not rewritten as expected")
	}
	if _, err := os.Stat(filepath.Join(out, ".nojekyll")); err != nil {
		t.Error(err)
	}
}
