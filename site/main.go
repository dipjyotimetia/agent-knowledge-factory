// Command site renders the repository's Markdown documentation into a static,
// editorial-styled website for GitHub Pages.
//
// It reads a fixed set of first-party Markdown files (the README, docs/,
// runbooks, ADRs and project files), rewrites links between them to the
// generated pages, points links to source files at GitHub, and writes plain
// HTML, CSS and JavaScript. It runs no code from the documents and fetches
// nothing at build time.
//
//	go run . -root .. -out out
package main

import (
	"bytes"
	"embed"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed assets
var assetFS embed.FS

// section groups pages in the navigation, in this order.
type section struct {
	Key   string
	Title string
	Blurb string
}

var sections = []section{
	{"guides", "Guides", "How the factory works, what it guards and how to run it."},
	{"runbooks", "Runbooks", "Step-by-step procedures for operators."},
	{"decisions", "Decisions", "Architecture decision records: what was chosen and why."},
	{"showcase", "Showcase", "The synthetic banking fixture and its learning cycle."},
	{"project", "Project", "Contributing, security reporting and the changelog."},
}

// sources lists the rendered files, repository-relative, by section. Globs are
// expanded and sorted.
var sources = []struct {
	section string
	glob    string
}{
	{"guides", "README.md"},
	{"guides", "docs/README.md"},
	{"guides", "docs/onboarding.md"},
	{"guides", "docs/getting-started.md"},
	{"guides", "docs/glossary.md"},
	{"guides", "docs/architecture.md"},
	{"guides", "docs/security.md"},
	{"guides", "docs/codebase-map.md"},
	{"guides", "docs/operations-guide.md"},
	{"guides", "docs/cli-reference.md"},
	{"guides", "docs/evaluation.md"},
	{"guides", "docs/release-checklist.md"},
	{"runbooks", "docs/runbooks/*.md"},
	{"decisions", "docs/adr/README.md"},
	{"decisions", "docs/adr/0*.md"},
	{"showcase", "examples/banking/README.md"},
	{"project", "CONTRIBUTING.md"},
	{"project", "SECURITY.md"},
	{"project", "CODE_OF_CONDUCT.md"},
	{"project", "AGENTS.md"},
	{"project", "CHANGELOG.md"},
}

// titles overrides the first heading where it would be ambiguous in the
// navigation.
var titles = map[string]string{
	"README.md":                  "Overview",
	"docs/README.md":             "Documentation index",
	"docs/runbooks/README.md":    "Operator runbook",
	"docs/adr/README.md":         "Decision records index",
	"examples/banking/README.md": "Banking fixture",
}

// copied lists non-Markdown files served as they are, so links to them work.
var copied = []string{
	"docs/diagrams/architecture.html",
	"docs/assets/demo.gif",
	"docs/assets/docs-site.png",
	"docs/assets/learning-loop.gif",
	"docs/assets/mcp-inspector.png",
	"docs/assets/temporal-investigation.png",
}

type heading struct {
	Level int
	ID    string
	Text  string
}

type page struct {
	Src         string // repository-relative Markdown path
	Out         string // site-relative HTML path
	Section     string
	Title       string
	Description string
	Minutes     int
	TOC         []heading
	Body        []byte // rendered Markdown, spliced in at bodySlot
	HasMermaid  bool
	Prev, Next  *page
}

type config struct {
	root    string
	out     string
	repoURL string
	branch  string
}

func main() {
	var c config
	flag.StringVar(&c.root, "root", "..", "repository root")
	flag.StringVar(&c.out, "out", "out", "output directory")
	flag.StringVar(&c.repoURL, "repo", "https://github.com/dipjyotimetia/agent-knowledge-factory", "repository URL for source links")
	flag.StringVar(&c.branch, "branch", "main", "branch for source links")
	flag.Parse()
	if err := build(c); err != nil {
		log.Fatal(err)
	}
}

// outPath maps a Markdown source to its page path.
func outPath(src string) string {
	return strings.TrimSuffix(src, ".md") + ".html"
}

func collect(root string) ([]*page, error) {
	var pages []*page
	seen := map[string]bool{}
	for _, s := range sources {
		matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(s.glob)))
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("no file matches %s", s.glob)
		}
		sort.Strings(matches)
		for _, m := range matches {
			rel, err := filepath.Rel(root, m)
			if err != nil {
				return nil, err
			}
			rel = filepath.ToSlash(rel)
			if seen[rel] {
				continue
			}
			seen[rel] = true
			pages = append(pages, &page{Src: rel, Out: outPath(rel), Section: s.section})
		}
	}
	return pages, nil
}

func build(c config) error {
	pages, err := collect(c.root)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, p := range pages {
		known[p.Src] = true
	}
	for _, f := range copied {
		known[f] = true
	}
	r := &renderer{root: c.root, known: known, repoURL: strings.TrimSuffix(c.repoURL, "/"), branch: c.branch}
	for _, p := range pages {
		raw, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(p.Src)))
		if err != nil {
			return err
		}
		if err := r.render(p, raw); err != nil {
			return fmt.Errorf("%s: %w", p.Src, err)
		}
	}
	if len(r.unresolved) > 0 {
		return fmt.Errorf("links to files that do not exist:\n  %s", strings.Join(r.unresolved, "\n  "))
	}
	linkNeighbours(pages)

	tpl, err := template.New("").Funcs(template.FuncMap{
		"rel":     relLink,
		"section": sectionTitle,
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return err
	}
	if err := os.RemoveAll(c.out); err != nil {
		return err
	}
	if err := os.MkdirAll(c.out, 0o750); err != nil {
		return err
	}
	w, err := os.OpenRoot(c.out)
	if err != nil {
		return err
	}
	defer w.Close()
	nav := navigation(pages)
	year := time.Now().UTC().Year()
	for _, p := range pages {
		data := map[string]any{"Page": p, "Nav": nav, "Year": year, "RepoURL": r.repoURL, "Branch": r.branch}
		if err := writeTemplate(w, tpl, "page.html", p.Out, data, p.Body); err != nil {
			return err
		}
	}
	index := &page{Out: "index.html", Title: "Agent Knowledge Factory"}
	data := map[string]any{"Page": index, "Nav": nav, "Year": year, "RepoURL": r.repoURL, "Branch": r.branch}
	if err := writeTemplate(w, tpl, "index.html", index.Out, data, nil); err != nil {
		return err
	}
	if err := copyAssets(w); err != nil {
		return err
	}
	for _, f := range copied {
		b, err := os.ReadFile(filepath.Join(c.root, filepath.FromSlash(f)))
		if err != nil {
			return err
		}
		if err := writeFile(w, f, b); err != nil {
			return err
		}
	}
	// GitHub Pages: serve files as they are, without Jekyll.
	if err := writeFile(w, ".nojekyll", nil); err != nil {
		return err
	}
	log.Printf("wrote %d pages to %s", len(pages)+1, c.out)
	return nil
}

type navSection struct {
	section
	Pages []*page
}

func navigation(pages []*page) []navSection {
	var out []navSection
	for _, s := range sections {
		ns := navSection{section: s}
		for _, p := range pages {
			if p.Section == s.Key {
				ns.Pages = append(ns.Pages, p)
			}
		}
		out = append(out, ns)
	}
	return out
}

func linkNeighbours(pages []*page) {
	for i, p := range pages {
		if i > 0 && pages[i-1].Section == p.Section {
			p.Prev = pages[i-1]
		}
		if i+1 < len(pages) && pages[i+1].Section == p.Section {
			p.Next = pages[i+1]
		}
	}
}

func sectionTitle(key string) string {
	for _, s := range sections {
		if s.Key == key {
			return s.Title
		}
	}
	return ""
}

// relLink returns the link from page path from to site path to.
func relLink(from, to string) string {
	dir := path.Dir(from)
	if dir == "." {
		return to
	}
	up := strings.Repeat("../", strings.Count(dir, "/")+1)
	return up + to
}

// bodySlot is the element in page.html that the rendered Markdown replaces.
// The body is spliced into the executed template rather than passed through
// html/template as trusted HTML: it is goldmark's output for first-party
// documents, with raw HTML in the Markdown dropped.
const bodySlot = `<div class="prose" data-body></div>`

func writeTemplate(w *os.Root, tpl *template.Template, name, dst string, data any, body []byte) error {
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, name, data); err != nil {
		return fmt.Errorf("%s: %w", dst, err)
	}
	out := buf.Bytes()
	if body != nil {
		if bytes.Count(out, []byte(bodySlot)) != 1 {
			return fmt.Errorf("%s: template must contain the body slot exactly once", dst)
		}
		slot := []byte(bodySlot)
		filled := append(append([]byte(`<div class="prose">`+"\n"), body...), "</div>"...)
		out = bytes.Replace(out, slot, filled, 1)
	}
	return writeFile(w, dst, out)
}

// writeFile writes a site-relative, slash-separated path inside the output
// root. os.Root refuses a path that escapes it.
func writeFile(w *os.Root, dst string, b []byte) error {
	if dir := path.Dir(dst); dir != "." {
		if err := w.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return w.WriteFile(dst, b, 0o600)
}

func copyAssets(w *os.Root) error {
	return fs.WalkDir(assetFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := assetFS.ReadFile(p)
		if err != nil {
			return err
		}
		return writeFile(w, p, b)
	})
}

type renderer struct {
	root       string
	known      map[string]bool
	repoURL    string
	branch     string
	unresolved []string
}

var (
	mermaidBlock = regexp.MustCompile(`(?s)<pre><code class="language-mermaid">(.*?)</code></pre>`)
	wordRE       = regexp.MustCompile(`\S+`)
)

func (r *renderer) render(p *page, raw []byte) error {
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	)
	doc := md.Parser().Parse(text.NewReader(raw))
	srcDir := path.Dir(p.Src)
	var h1 ast.Node
	ledeSet := false
	err := ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Heading:
			t := plainText(n, raw)
			if n.Level == 1 && h1 == nil {
				h1 = n
				p.Title = t
				return ast.WalkSkipChildren, nil
			}
			if n.Level <= 3 {
				id, _ := n.AttributeString("id")
				idStr, _ := id.([]byte)
				p.TOC = append(p.TOC, heading{Level: n.Level, ID: string(idStr), Text: t})
			}
		case *ast.Paragraph:
			if n.Parent() != doc {
				break
			}
			t := plainText(n, raw)
			if !ledeSet {
				ledeSet = true
				n.SetAttributeString("class", []byte("lede"))
			}
			if p.Description == "" && !isMetadata(t) {
				p.Description = summarize(t, 220)
			}
		case *ast.Link:
			n.Destination = []byte(r.rewrite(p, srcDir, string(n.Destination)))
		case *ast.Image:
			n.Destination = []byte(r.rewrite(p, srcDir, string(n.Destination)))
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return err
	}
	if h1 != nil {
		doc.RemoveChild(doc, h1)
	}
	if t, ok := titles[p.Src]; ok {
		p.Title = t
	}
	if p.Title == "" {
		p.Title = path.Base(p.Src)
	}
	var buf bytes.Buffer
	if err := md.Renderer().Render(&buf, raw, doc); err != nil {
		return err
	}
	html := buf.String()
	if mermaidBlock.MatchString(html) {
		p.HasMermaid = true
		html = mermaidBlock.ReplaceAllString(html, `<pre class="mermaid">$1</pre>`)
	}
	html = strings.ReplaceAll(html, "<table>", `<div class="table-wrap"><table>`)
	html = strings.ReplaceAll(html, "</table>", "</table></div>")
	p.Body = []byte(html)
	words := len(wordRE.FindAll(raw, -1))
	p.Minutes = max(1, (words+229)/230)
	return nil
}

// rewrite maps a link in page p to the generated site or to GitHub.
func (r *renderer) rewrite(p *page, srcDir, dest string) string {
	if dest == "" || strings.HasPrefix(dest, "#") || strings.HasPrefix(dest, "//") {
		return dest
	}
	u, err := url.Parse(dest)
	if err != nil || u.Scheme != "" {
		return dest
	}
	frag := ""
	if u.Fragment != "" {
		frag = "#" + u.Fragment
	}
	var target string
	if strings.HasPrefix(u.Path, "/") {
		target = path.Clean(strings.TrimPrefix(u.Path, "/"))
	} else {
		target = path.Clean(path.Join(srcDir, u.Path))
	}
	if strings.HasPrefix(target, "..") {
		return dest
	}
	isDir := strings.HasSuffix(u.Path, "/")
	if r.known[target] {
		out := target
		if strings.HasSuffix(target, ".md") {
			out = outPath(target)
		}
		return relLink(p.Out, out) + frag
	}
	if r.known[path.Join(target, "README.md")] {
		return relLink(p.Out, outPath(path.Join(target, "README.md"))) + frag
	}
	if _, err := os.Stat(filepath.Join(r.root, filepath.FromSlash(target))); err != nil {
		r.unresolved = append(r.unresolved, p.Src+" -> "+dest)
	}
	kind := "blob"
	if isDir || path.Ext(target) == "" {
		kind = "tree"
	}
	if target == "." {
		return r.repoURL + frag
	}
	return r.repoURL + "/" + kind + "/" + r.branch + "/" + target + frag
}

// plainText returns the text of a node and its descendants.
func plainText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := c.(type) {
		case *ast.Text:
			b.Write(t.Segment.Value(src))
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(t.Value)
		case *ast.CodeSpan:
			for ch := t.FirstChild(); ch != nil; ch = ch.NextSibling() {
				if tx, ok := ch.(*ast.Text); ok {
					b.Write(tx.Segment.Value(src))
				}
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

// isMetadata reports whether a paragraph is an ADR status line or similar
// header rather than prose worth quoting as a description.
func isMetadata(s string) bool {
	for _, prefix := range []string{"Status:", "Date:", "Status ", "Supersedes", "Superseded"} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func summarize(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	cut := strings.LastIndex(s[:n], " ")
	if cut <= 0 {
		cut = n
	}
	return strings.TrimRight(s[:cut], ",;:") + "…"
}
