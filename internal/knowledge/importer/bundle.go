package importer

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"go.yaml.in/yaml/v3"
)

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slug lowercases s and keeps ASCII letters and digits, joined by single
// dashes, at most 64 bytes.
func slug(s string) string {
	s = nonSlug.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if len(s) > 64 {
		s = strings.TrimRight(s[:64], "-")
	}
	return s
}

// reserved base names have a meaning of their own in an OKF bundle or a skills
// tree, so an imported page never takes them.
var reserved = map[string]bool{"index": true, "log": true, "readme": true, "agents": true, "contributing": true, "skill": true}

// maxDepth bounds the directory depth of an output path.
const maxDepth = 8

// basePath is the deterministic output path of a source, without suffix or
// extension: prefix/label/dir.../name.
func basePath(prefix string, c candidate) string {
	segs := []string{prefix, slug(c.label)}
	parts := strings.Split(c.rel, "/")
	dirs := parts[:len(parts)-1]
	if len(dirs) > maxDepth {
		dirs = dirs[:maxDepth]
	}
	for _, d := range dirs {
		s := slug(d)
		if s == "" {
			s = "dir"
		}
		segs = append(segs, s)
	}
	name := parts[len(parts)-1]
	name = strings.TrimSuffix(name, path.Ext(name))
	s := slug(name)
	if s == "" {
		s = "item"
	}
	if reserved[s] {
		s += "-page"
	}
	segs = append(segs, s)
	return strings.Join(segs, "/")
}

// assign picks the output path. A source imported before keeps its path.
// Otherwise the first free name of base.md, base-2.md, ... is taken, in the
// sorted order of sources, so the same input gives the same paths.
func assign(prefix string, c candidate, ex *existingTree, taken map[string]bool) (string, error) {
	base := basePath(prefix, c)
	if prev, ok := ex.bySource[c.source]; ok && strings.HasPrefix(prev.path, prefix+"/") {
		return prev.path, nil
	}
	for i := 1; i <= 1000; i++ {
		p := base + ".md"
		if i > 1 {
			p = fmt.Sprintf("%s-%d.md", base, i)
		}
		key := strings.ToLower(p)
		if taken[key] || ex.dirs[strings.ToLower(strings.TrimSuffix(p, ".md"))] {
			continue
		}
		if !publish.SafeTreePath(p) {
			return "", errors.New("unsafe output path")
		}
		taken[key] = true
		return p, nil
	}
	return "", errors.New("too many name collisions")
}

func humanize(rel string) string {
	name := path.Base(rel)
	name = strings.TrimSuffix(name, path.Ext(name))
	name = strings.TrimSpace(collapse(strings.NewReplacer("-", " ", "_", " ", ".", " ").Replace(name)))
	name = plainLine(cleanText(name))
	if name == "" {
		return "Imported item"
	}
	return name
}

type actor struct {
	By string `yaml:"by"`
	At string `yaml:"at"`
}

type provenance struct {
	Source     string   `yaml:"source"`
	Format     string   `yaml:"format"`
	SHA256     string   `yaml:"sha256"`
	ImportedAt string   `yaml:"imported_at"`
	Redacted   []string `yaml:"redacted_rules,omitempty"`
}

type frontMatter struct {
	Type        string     `yaml:"type"`
	Title       string     `yaml:"title"`
	Description string     `yaml:"description,omitempty"`
	Status      string     `yaml:"status"`
	Tags        []string   `yaml:"tags,flow"`
	ID          string     `yaml:"x-akf-id"`
	Owner       string     `yaml:"x-akf-owner,omitempty"`
	Domain      string     `yaml:"x-akf-domain,omitempty"`
	Generated   actor      `yaml:"generated"`
	Import      provenance `yaml:"x-akf-import"`
}

// render builds the file text. Frontmatter is produced by a YAML encoder, so
// no source text can close it or add a key.
func render(item Item, c candidate, opt Options) (string, error) {
	a := resolve(opt.Mapping, opt.Flags, c.source)
	tags := []string{Tag}
	for _, t := range a.Tags {
		if t != Tag {
			tags = append(tags, t)
		}
	}
	body := item.content
	id := sha256.Sum256([]byte(item.Path))
	fm := frontMatter{
		Type:        a.Type,
		Title:       item.Title,
		Description: summary(body, 200),
		Status:      Status,
		Tags:        tags,
		ID:          "import-" + hex.EncodeToString(id[:8]),
		Owner:       a.Owner,
		Domain:      a.Domain,
		Generated:   actor{By: GeneratedBy, At: opt.Now.Format(time.RFC3339)},
		Import: provenance{
			Source: c.source, Format: item.Format, SHA256: item.SHA256,
			ImportedAt: opt.Now.Format(time.RFC3339), Redacted: item.Redacted,
		},
	}
	raw, err := yaml.Marshal(fm)
	if err != nil {
		return "", err
	}
	return "---\n" + string(raw) + "---\n\n" + body + "\n", nil
}

func relSlash(root, p string) (string, error) {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

type prior struct{ path, sha string }

type existingTree struct {
	files    map[string]string // imported .md files under prefix: path -> text
	dirs     map[string]bool   // lowercased directories under prefix
	bySource map[string]prior
}

// scanExisting reads earlier imports under OutDir/prefix so a re-run keeps
// paths stable and does not overwrite a file it did not create.
func scanExisting(outDir, prefix string) (*existingTree, error) {
	ex := &existingTree{files: map[string]string{}, dirs: map[string]bool{}, bySource: map[string]prior{}}
	root, err := os.OpenRoot(outDir)
	if errors.Is(err, fs.ErrNotExist) {
		return ex, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if _, err := root.Lstat(prefix); errors.Is(err, fs.ErrNotExist) {
		return ex, nil
	}
	err = fs.WalkDir(root.FS(), prefix, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			ex.dirs[strings.ToLower(p)] = true
			return nil
		}
		ex.files[p] = ""
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() || !strings.HasSuffix(p, ".md") {
			return nil
		}
		f, err := root.Open(p)
		if err != nil {
			return err
		}
		raw, err := io.ReadAll(io.LimitReader(f, MaxOutputBytes+1))
		_ = f.Close()
		if err != nil {
			return err
		}
		text := string(raw)
		ex.files[p] = text
		fm, _, has := frontmatter.Split(text)
		if !has {
			return nil
		}
		meta, problems := frontmatter.Parse(fm)
		if len(problems) > 0 {
			return nil
		}
		prov, _ := meta[KeyImport].(map[string]any)
		src, _ := prov["source"].(string)
		sha, _ := prov["sha256"].(string)
		if src != "" {
			if _, dup := ex.bySource[src]; !dup {
				ex.bySource[src] = prior{path: p, sha: sha}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ex, nil
}

// validateItems runs the bundle validators over the generated items before
// anything is written: OKF parsing, citable sections, the secret scan, and
// lifecycle checks against the rest of the checkout (duplicate ids and URIs,
// owner required for a new item).
func validateItems(opt Options, items []Item) []string {
	var diags []string
	generated := map[string]bool{}
	var concepts []okf.Concept
	for _, it := range items {
		generated[it.Path] = true
		c, ds, ok := okf.ParseConcept(it.Path, []byte(it.content), opt.Now)
		for _, d := range ds {
			diags = append(diags, d.String())
		}
		if !ok {
			diags = append(diags, okf.Diagnostic{Path: it.Path, Severity: okf.SeverityError, Message: "generated file is not a concept"}.String())
			continue
		}
		if c.Status != Status {
			diags = append(diags, okf.Diagnostic{Path: it.Path, Severity: okf.SeverityError, Message: "generated status is not draft"}.String())
		}
		if len(sections.Split(c.Body, 0)) == 0 {
			diags = append(diags, okf.Diagnostic{Path: it.Path, Severity: okf.SeverityError, Message: "body has no citable section"}.String())
		}
		concepts = append(concepts, c)
	}
	bundle := &okf.Bundle{URIPrefix: "kb://bundle"}
	if info, err := os.Stat(opt.OutDir); err == nil && info.IsDir() {
		if loaded, err := okf.Load(opt.OutDir, okf.Options{Now: opt.Now}); err == nil {
			bundle = loaded
		}
	}
	var merged []okf.Concept
	for _, c := range bundle.Concepts {
		if !generated[c.Path] {
			merged = append(merged, c)
		}
	}
	bundle.Concepts = append(merged, concepts...)
	findings := lifecycle.Check(lifecycle.BundleItems(bundle, nil, func(p string) bool { return generated[p] }),
		lifecycle.CheckOptions{Policy: lifecycle.Policy{Configured: true}})
	for _, f := range findings {
		if generated[f.Path] {
			diags = append(diags, f.Diagnostic().String())
		}
	}
	return diags
}

// ValidateBundle runs the checks of `kfactory validate` that apply to an
// imported tree: OKF conformance, Agent Skills and lifecycle structure. It
// returns the diagnostics as text.
func ValidateBundle(dir string) ([]string, error) {
	bundle, err := okf.Load(dir, okf.Options{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range bundle.Diagnostics {
		out = append(out, d.String())
	}
	loaded, err := skills.LoadTree(dir)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, s := range loaded {
		for _, d := range s.Diagnostics {
			out = append(out, fmt.Sprintf("%s: %s: %s", s.Name, d.Severity, d.Message))
		}
		if rel, err := relSlash(bundle.Root, s.Dir); err == nil {
			dirs = append(dirs, rel)
		}
	}
	for _, f := range lifecycle.Check(lifecycle.BundleItems(bundle, dirs, nil), lifecycle.CheckOptions{}) {
		out = append(out, f.Diagnostic().String())
	}
	return out, nil
}

func hasError(diags []string) bool {
	for _, d := range diags {
		if strings.Contains(d, ": "+string(okf.SeverityError)+": ") {
			return true
		}
	}
	return false
}

// write stores the items under OutDir through os.Root, so a symlink in the
// checkout cannot redirect a write outside it. Each file is written to a
// temporary name and renamed into place.
func write(opt Options, rep *Report) error {
	if err := os.MkdirAll(opt.OutDir, 0o750); err != nil {
		return err
	}
	root, err := os.OpenRoot(opt.OutDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat("index.md"); errors.Is(err, fs.ErrNotExist) {
		idx, err := yaml.Marshal(struct {
			Version string `yaml:"okf_version"`
			Title   string `yaml:"title"`
		}{"0.3", opt.BundleTitle})
		if err != nil {
			return err
		}
		if err := writeFile(root, "index.md", "---\n"+string(idx)+"---\n\n# "+plainLine(opt.BundleTitle)+"\n"); err != nil {
			return err
		}
	}
	items := append([]Item(nil), rep.Items...)
	slices.SortFunc(items, func(a, b Item) int { return cmp.Compare(a.Path, b.Path) })
	for _, it := range items {
		if it.Action == "unchanged" {
			continue
		}
		if err := root.MkdirAll(path.Dir(it.Path), 0o750); err != nil {
			return err
		}
		if err := writeFile(root, it.Path, it.content); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(root *os.Root, name, content string) error {
	if info, err := root.Lstat(name); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("import: %s exists and is not a regular file", name)
	}
	tmp := name + ".akf-import.tmp"
	if err := root.WriteFile(tmp, []byte(content), 0o640); err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}
