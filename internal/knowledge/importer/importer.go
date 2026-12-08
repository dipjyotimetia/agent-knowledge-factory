// Package importer converts a local directory of Markdown, HTML, plain text,
// docx and PDF files into OKF v0.3 concepts in a local knowledge checkout.
//
// It is the bootstrap path for existing content. It never writes to Git,
// pushes, opens a pull request, calls a model, fetches a URL or executes
// anything it reads: a person reviews the generated files, commits them and
// opens a pull request, and publication validates them like any other change.
// Every generated concept is status draft, so retrieval does not serve it
// until a reviewer promotes it. Input is untrusted: symlinks and hidden files
// are skipped, sizes are capped, binary junk is refused, secrets are rejected
// or redacted, and text that reads like an instruction is kept as data.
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
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/textextract"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
)

// Defaults and fixed bounds.
const (
	DefaultType         = "Note"
	DefaultPrefix       = "imported"
	DefaultMaxFileBytes = 8 << 20
	DefaultMaxFiles     = 4000
	// MaxOutputBytes is the publication gate's per-file cap.
	MaxOutputBytes = 1 << 20
	// MaxTreeBytes is the publication gate's whole-tree cap. Exceeding it is
	// a warning: the checkout may hold other content too.
	MaxTreeBytes = 24 << 20
	// Status keeps imported items out of default search until reviewed.
	Status = "draft"
	// GeneratedBy is the OKF generated.by value of an imported item.
	GeneratedBy = "import:kfactory"
	// KeyImport holds the provenance of an imported item.
	KeyImport = "x-akf-import"
	// Tag is added to every imported item.
	Tag = "imported"
)

// Formats.
const (
	FormatMarkdown = "markdown"
	FormatHTML     = "html"
	FormatText     = "text"
	FormatDocx     = "docx"
	FormatPDF      = "pdf"
)

// Options configure Run.
type Options struct {
	// Inputs are directories or files on the local disk.
	Inputs []string
	// OutDir is a local checkout of the knowledge repository.
	OutDir string
	// Prefix is the directory under OutDir that receives the items.
	Prefix string
	// Label names the source in provenance and in the output path. Default:
	// the base name of each input directory.
	Label string
	// Flags is the owner, domain, type and tags given on the command line.
	Flags   Assignment
	Mapping *Mapping
	// RedactSecrets replaces lines that match a secret rule instead of
	// skipping the file.
	RedactSecrets bool
	DryRun        bool
	MaxFileBytes  int64
	MaxFiles      int
	BundleTitle   string
	Now           time.Time
}

// Item is one generated concept.
type Item struct {
	Source   string   `json:"source"`
	Path     string   `json:"path"`
	Format   string   `json:"format"`
	SHA256   string   `json:"sha256"`
	Title    string   `json:"title"`
	Owner    string   `json:"owner,omitempty"`
	Action   string   `json:"action"` // create, update, unchanged
	Redacted []string `json:"redacted_rules,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	content  string
}

// Skip is one input that produced no concept.
type Skip struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

// Report is the result of Run. It never holds document text.
type Report struct {
	DryRun      bool           `json:"dry_run"`
	OutDir      string         `json:"out_dir"`
	Scanned     int            `json:"scanned"`
	Imported    int            `json:"imported"`
	Unchanged   int            `json:"unchanged"`
	Skipped     int            `json:"skipped"`
	ByFormat    map[string]int `json:"by_format"`
	Items       []Item         `json:"items"`
	Skips       []Skip         `json:"skips"`
	Diagnostics []string       `json:"diagnostics"`
	Warnings    []string       `json:"warnings"`
	Valid       bool           `json:"valid"`
	Written     bool           `json:"written"`
}

// ErrInvalid is returned by callers when Report.Valid is false.
var ErrInvalid = errors.New("import validation failed")

type candidate struct {
	root   *os.Root
	name   string // path inside root, slash separated
	rel    string // path under the input root, used for the output path
	label  string
	source string // label/rel, used in provenance
	format string
}

// Run converts the inputs. With DryRun nothing is written. Without it the
// files are written only when every generated item validates.
func Run(opt Options) (*Report, error) {
	if err := normalize(&opt); err != nil {
		return nil, err
	}
	rep := &Report{DryRun: opt.DryRun, OutDir: opt.OutDir, ByFormat: map[string]int{}, Items: []Item{}, Skips: []Skip{}, Diagnostics: []string{}, Warnings: []string{}}
	cands, roots, err := discover(opt, rep)
	defer func() {
		for _, r := range roots {
			_ = r.Close()
		}
	}()
	if err != nil {
		return nil, err
	}
	if len(cands) > opt.MaxFiles {
		return nil, fmt.Errorf("import: %d candidate files exceed the limit of %d", len(cands), opt.MaxFiles)
	}
	existing, err := scanExisting(opt.OutDir, opt.Prefix)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	for p := range existing.files {
		taken[strings.ToLower(p)] = true
	}
	rep.Scanned = len(cands) + len(rep.Skips)
	total := 0
	for _, c := range cands {
		item, skip := convert(opt, c)
		if skip != nil {
			rep.Skips = append(rep.Skips, *skip)
			continue
		}
		p, err := assign(opt.Prefix, c, existing, taken)
		if err != nil {
			rep.Skips = append(rep.Skips, Skip{Source: c.source, Reason: "path", Detail: err.Error()})
			continue
		}
		item.Path = p
		item.Owner = resolve(opt.Mapping, opt.Flags, c.source).Owner
		item.content, err = render(item, c, opt)
		if err != nil {
			rep.Skips = append(rep.Skips, Skip{Source: c.source, Reason: "render", Detail: err.Error()})
			continue
		}
		if prev, ok := existing.bySource[c.source]; ok && prev.path == p {
			item.Action = "update"
			if prev.sha == item.SHA256 {
				item.Action = "unchanged"
				item.content = existing.files[p]
			}
		} else {
			item.Action = "create"
		}
		if len(item.content) > MaxOutputBytes {
			rep.Skips = append(rep.Skips, Skip{Source: c.source, Reason: "output-too-large", Detail: fmt.Sprintf("more than %d bytes", MaxOutputBytes)})
			delete(taken, strings.ToLower(p))
			continue
		}
		if findings := policy.ScanSecrets("document", item.content); len(findings) > 0 {
			rep.Skips = append(rep.Skips, Skip{Source: c.source, Reason: "secret-detected", Detail: ruleNames(findings)})
			delete(taken, strings.ToLower(p))
			continue
		}
		total += len(item.content)
		rep.ByFormat[item.Format]++
		rep.Items = append(rep.Items, item)
	}
	for _, it := range rep.Items {
		if it.Action == "unchanged" {
			rep.Unchanged++
		} else {
			rep.Imported++
		}
	}
	rep.Skipped = len(rep.Skips)
	if total > MaxTreeBytes {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("generated content is %d bytes; publication refuses a tree above %d bytes", total, MaxTreeBytes))
	}
	rep.Diagnostics = append(rep.Diagnostics, validateItems(opt, rep.Items)...)
	rep.Valid = !hasError(rep.Diagnostics)
	if opt.DryRun || !rep.Valid {
		return rep, nil
	}
	if err := write(opt, rep); err != nil {
		return rep, err
	}
	rep.Written = true
	diags, err := ValidateBundle(opt.OutDir)
	if err != nil {
		return rep, err
	}
	rep.Diagnostics = append(rep.Diagnostics, diags...)
	rep.Valid = !hasError(rep.Diagnostics)
	return rep, nil
}

func normalize(opt *Options) error {
	if len(opt.Inputs) == 0 {
		return errors.New("import: no input")
	}
	if opt.OutDir == "" {
		return errors.New("import: no output directory")
	}
	if opt.Prefix == "" {
		opt.Prefix = DefaultPrefix
	}
	opt.Prefix = strings.Trim(filepath.ToSlash(opt.Prefix), "/")
	for seg := range strings.SplitSeq(opt.Prefix, "/") {
		if seg == "" || slug(seg) != seg {
			return fmt.Errorf("import: prefix segment %q must be lowercase letters, digits and dashes", seg)
		}
	}
	if !publish.SafeTreePath(opt.Prefix) {
		return errors.New("import: unsafe prefix")
	}
	if opt.Label != "" && slug(opt.Label) != opt.Label {
		return errors.New("import: label must be lowercase letters, digits and dashes")
	}
	if opt.MaxFileBytes <= 0 {
		opt.MaxFileBytes = DefaultMaxFileBytes
	}
	if opt.MaxFiles <= 0 {
		opt.MaxFiles = DefaultMaxFiles
	}
	if opt.BundleTitle == "" {
		opt.BundleTitle = "Imported knowledge"
	}
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	opt.Now = opt.Now.UTC().Truncate(time.Second)
	if err := checkAssignment("flags", opt.Flags); err != nil {
		return err
	}
	if opt.Mapping != nil {
		if err := checkAssignment("mapping defaults", opt.Mapping.Defaults); err != nil {
			return err
		}
		for i, r := range opt.Mapping.Rules {
			if err := checkAssignment(fmt.Sprintf("mapping rule %d", i+1), r.Assignment); err != nil {
				return err
			}
		}
	}
	out, err := filepath.Abs(opt.OutDir)
	if err != nil {
		return err
	}
	opt.OutDir = out
	return nil
}

// checkAssignment validates owner and domain with the lifecycle parser
// itself, so the importer cannot accept a value the validator rejects.
func checkAssignment(where string, a Assignment) error {
	ext := map[string]any{}
	if a.Owner != "" {
		ext[lifecycle.KeyOwner] = a.Owner
	}
	if a.Domain != "" {
		ext[lifecycle.KeyDomain] = a.Domain
	}
	if m := lifecycle.FromConcept(okf.Concept{Extensions: ext}, "kb://check"); len(m.Problems) > 0 {
		return fmt.Errorf("import: %s: %s", where, strings.Join(m.Problems, ", "))
	}
	if a.Type != "" && (len(a.Type) > 64 || strings.ContainsAny(a.Type, "\n\r:#")) {
		return fmt.Errorf("import: %s: invalid type", where)
	}
	for _, t := range a.Tags {
		if t != "" && slug(t) != t {
			return fmt.Errorf("import: %s: tag must be lowercase letters, digits and dashes", where)
		}
	}
	return nil
}

// discover lists candidate files. Directories are walked through os.Root,
// which refuses any path that leaves the input root. Symlinks, hidden entries
// and non-regular files are skipped and never followed.
func discover(opt Options, rep *Report) ([]candidate, []*os.Root, error) {
	var out []candidate
	var roots []*os.Root
	labels := map[string]int{}
	uniqueLabel := func(l string) string {
		if l == "" {
			l = "source"
		}
		labels[l]++
		if labels[l] == 1 {
			return l
		}
		return fmt.Sprintf("%s-%d", l, labels[l])
	}
	for _, input := range opt.Inputs {
		abs, err := filepath.Abs(input)
		if err != nil {
			return nil, roots, err
		}
		if within(abs, opt.OutDir) || within(opt.OutDir, abs) {
			return nil, roots, fmt.Errorf("import: input %s and output %s must not contain each other", input, opt.OutDir)
		}
		info, err := os.Lstat(abs)
		if err != nil {
			return nil, roots, fmt.Errorf("import: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, roots, fmt.Errorf("import: input %s is a symlink; pass the real path", input)
		}
		if info.Mode().IsRegular() {
			root, err := os.OpenRoot(filepath.Dir(abs))
			if err != nil {
				return nil, roots, err
			}
			roots = append(roots, root)
			label := opt.Label
			if label == "" {
				label = slug(filepath.Base(filepath.Dir(abs)))
			}
			label = uniqueLabel(label)
			name := filepath.Base(abs)
			c := candidate{root: root, name: name, rel: name, label: label, source: label + "/" + name}
			if f, ok := formatOf(name); ok {
				c.format = f
				out = append(out, c)
			} else {
				rep.Skips = append(rep.Skips, Skip{Source: c.source, Reason: "unsupported-format"})
			}
			continue
		}
		if !info.IsDir() {
			return nil, roots, fmt.Errorf("import: input %s is not a file or directory", input)
		}
		root, err := os.OpenRoot(abs)
		if err != nil {
			return nil, roots, err
		}
		roots = append(roots, root)
		label := opt.Label
		if label == "" {
			label = slug(filepath.Base(abs))
		}
		label = uniqueLabel(label)
		err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if p == "." {
				return walkErr
			}
			source := label + "/" + p
			if walkErr != nil {
				rep.Skips = append(rep.Skips, Skip{Source: source, Reason: "read-error"})
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") {
				rep.Skips = append(rep.Skips, Skip{Source: source, Reason: "hidden"})
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				rep.Skips = append(rep.Skips, Skip{Source: source, Reason: "symlink"})
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				rep.Skips = append(rep.Skips, Skip{Source: source, Reason: "not-regular"})
				return nil
			}
			f, ok := formatOf(p)
			if !ok {
				rep.Skips = append(rep.Skips, Skip{Source: source, Reason: "unsupported-format"})
				return nil
			}
			out = append(out, candidate{root: root, name: p, rel: p, label: label, source: source, format: f})
			return nil
		})
		if err != nil {
			return nil, roots, err
		}
	}
	slices.SortStableFunc(out, func(a, b candidate) int { return cmp.Compare(a.source, b.source) })
	return out, roots, nil
}

func within(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func formatOf(name string) (string, bool) {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return FormatMarkdown, true
	case ".html", ".htm":
		return FormatHTML, true
	case ".txt", ".text":
		return FormatText, true
	case ".docx":
		return FormatDocx, true
	case ".pdf":
		return FormatPDF, true
	}
	return "", false
}

// read opens a candidate through its root and reads at most limit bytes. The
// final path component is checked again with Lstat so a file swapped for a
// symlink after the walk is not followed.
//
// It returns a *Skip rather than an error on purpose: every failure here is a
// per-file outcome that the import reports and moves past, never one that
// stops the run, and a Skip carries the reason code the report needs.
func read(c candidate, limit int64) ([]byte, *Skip) {
	info, err := c.root.Lstat(c.name)
	if err != nil {
		return nil, &Skip{Source: c.source, Reason: "read-error"}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &Skip{Source: c.source, Reason: "symlink"}
	}
	if !info.Mode().IsRegular() {
		return nil, &Skip{Source: c.source, Reason: "not-regular"}
	}
	if info.Size() > limit {
		return nil, &Skip{Source: c.source, Reason: "too-large", Detail: fmt.Sprintf("more than %d bytes", limit)}
	}
	f, err := c.root.Open(c.name)
	if err != nil {
		return nil, &Skip{Source: c.source, Reason: "read-error"}
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, &Skip{Source: c.source, Reason: "read-error"}
	}
	if int64(len(raw)) > limit {
		return nil, &Skip{Source: c.source, Reason: "too-large", Detail: fmt.Sprintf("more than %d bytes", limit)}
	}
	return raw, nil
}

// convert reads and converts one candidate into an item without a path.
func convert(opt Options, c candidate) (Item, *Skip) {
	item := Item{Source: c.source, Format: c.format}
	if findings := policy.ScanSecrets("path", c.source); len(findings) > 0 {
		return item, &Skip{Source: c.source, Reason: "secret-in-path", Detail: ruleNames(findings)}
	}
	raw, skip := read(c, opt.MaxFileBytes)
	if skip != nil {
		return item, skip
	}
	digest := sha256.Sum256(raw)
	item.SHA256 = hex.EncodeToString(digest[:])
	var body, title string
	switch c.format {
	case FormatMarkdown, FormatHTML, FormatText:
		if !utf8.Valid(raw) || strings.ContainsRune(string(raw), 0) {
			return item, &Skip{Source: c.source, Reason: "not-text"}
		}
		text := cleanText(string(raw))
		switch c.format {
		case FormatMarkdown:
			fm, rest, has := frontmatter.Split(text)
			if has {
				if meta, problems := frontmatter.Parse(fm); len(problems) == 0 {
					if t, ok := meta["title"].(string); ok {
						title = plainLine(t)
					}
				}
				item.Warnings = append(item.Warnings, "source-frontmatter-replaced")
				text = rest
			}
			var stripped bool
			body, stripped = stripMarkdownHTML(text)
			if stripped {
				item.Warnings = append(item.Warnings, "raw-html-removed")
			}
			body = strings.TrimSpace(body)
		case FormatHTML:
			var err error
			body, title, err = htmlToMarkdown(text)
			if err != nil {
				return item, &Skip{Source: c.source, Reason: "extract-failed", Detail: "html"}
			}
			title = plainLine(cleanText(title))
		case FormatText:
			body = plainToMarkdown(text)
		}
	case FormatDocx:
		if !strings.HasPrefix(string(raw), "PK\x03\x04") {
			return item, &Skip{Source: c.source, Reason: "not-docx"}
		}
		text, err := textextract.DocxMarkdown(raw, int(opt.MaxFileBytes))
		if err != nil {
			return item, &Skip{Source: c.source, Reason: "extract-failed", Detail: reason(err)}
		}
		body = docxToMarkdown(text)
	case FormatPDF:
		if !strings.HasPrefix(string(raw), "%PDF-") {
			return item, &Skip{Source: c.source, Reason: "not-pdf"}
		}
		text, err := textextract.PDF(raw, int(opt.MaxFileBytes))
		if err != nil {
			return item, &Skip{Source: c.source, Reason: "extract-failed", Detail: reason(err)}
		}
		body = plainToMarkdown(text)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return item, &Skip{Source: c.source, Reason: "empty"}
	}
	if findings := policy.ScanSecrets("body", body); len(findings) > 0 {
		if !opt.RedactSecrets {
			return item, &Skip{Source: c.source, Reason: "secret-detected", Detail: ruleNames(findings)}
		}
		var rules []string
		body, rules = redact(body)
		item.Redacted = rules
		if left := policy.ScanSecrets("body", body); len(left) > 0 {
			return item, &Skip{Source: c.source, Reason: "secret-detected", Detail: ruleNames(left)}
		}
		if strings.TrimSpace(body) == "" {
			return item, &Skip{Source: c.source, Reason: "empty"}
		}
	}
	if title == "" {
		title = plainLine(firstHeading(body))
	}
	if title == "" || len(policy.ScanSecrets("title", title)) > 0 {
		title = humanize(c.rel)
	}
	item.Title = clip(title, 200)
	// content holds the converted body until render replaces it with the file.
	item.content = body
	return item, nil
}

func reason(err error) string {
	if re, ok := errors.AsType[*textextract.RejectedError](err); ok {
		return re.Reason
	}
	return "extract"
}

func ruleNames(findings []policy.Finding) string {
	seen := map[string]bool{}
	var names []string
	for _, f := range findings {
		if !seen[f.Rule] {
			seen[f.Rule] = true
			names = append(names, f.Rule)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// redact replaces every line that matches a secret rule, and every line of a
// PEM private key block, with a fixed marker. It returns the rule names.
func redact(body string) (string, []string) {
	lines := strings.Split(body, "\n")
	seen := map[string]bool{}
	inKey := false
	for i, line := range lines {
		if inKey {
			if strings.Contains(line, "-----END") {
				inKey = false
			}
			lines[i] = ""
			continue
		}
		findings := policy.ScanSecrets("line", line)
		if len(findings) == 0 {
			continue
		}
		for _, f := range findings {
			seen[f.Rule] = true
			if (f.Rule == "private-key" || f.Rule == "gcp-service-account-key") && !strings.Contains(line, "-----END") {
				inKey = true
			}
		}
		lines[i] = "[redacted by import]"
	}
	var rules []string
	for r := range seen {
		rules = append(rules, r)
	}
	slices.Sort(rules)
	return strings.Join(lines, "\n"), rules
}
