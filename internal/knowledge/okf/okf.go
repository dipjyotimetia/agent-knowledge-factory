// Package okf reads and validates an Open Knowledge Format v0.3 bundle.
// It does not execute attesters, executors, or any other file in the bundle.
package okf

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/frontmatter"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
)

// Severity is a diagnostic level. Error means the bundle is not conformant.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// MaxFileBytes is the largest Markdown file Read reads. A larger file is an
// error diagnostic and is not validated. Publication refuses a smaller size
// before this reader runs.
const MaxFileBytes = 8 << 20

// Diagnostic is one validator finding.
type Diagnostic struct {
	Path     string
	Severity Severity
	Message  string
}

func (d Diagnostic) String() string {
	return fmt.Sprintf("%s: %s: %s", d.Path, d.Severity, d.Message)
}

// Timestamp is an OKF instant. Date-only values are UTC midnight.
type Timestamp struct {
	Time  time.Time
	Raw   string
	Valid bool
}

// ActorEvent is a generated or verified record.
type ActorEvent struct {
	By string
	At Timestamp
}

// Source is one provenance entry. Ignored is set when the required resource is missing.
type Source struct {
	ID           string
	Resource     string
	Title        string
	Author       string
	UsageCount   *int
	LastModified Timestamp
	Ignored      bool
}

// Bundle is a directory of concepts plus the diagnostics raised while reading it.
type Bundle struct {
	Root        string
	Version     string
	Title       string
	Description string
	License     string
	URIPrefix   string
	Concepts    []Concept
	Diagnostics []Diagnostic
}

// Conformant reports whether any error-level diagnostic was raised.
func (b *Bundle) Conformant() bool {
	for _, d := range b.Diagnostics {
		if d.Severity == SeverityError {
			return false
		}
	}
	return true
}

// Concept is one OKF document. Index and log files are never concepts.
//
// Stale is the stale_after decision at load time. StaleAfter is the parsed
// instant (zero when absent or malformed), so a reader can decide staleness at
// read time with its own clock.
type Concept struct {
	ID             string
	Path           string
	Type           string
	Title          string
	Description    string
	Body           string
	Status         string
	StatusUnknown  bool
	TrustTier      string
	SupersededBy   string
	Stale          bool
	StaleAfter     time.Time
	StaleMalformed bool
	Tags           []string
	// Aliases are other names of the concept (x-akf-aliases): acronyms,
	// codenames and former names a reader may search for. They are indexed
	// with the title, so a query that names the concept by an alias finds it
	// without a word in common with the title.
	Aliases        []string
	Resource       string
	Sources        []Source
	Headings       []string
	Links          []Link
	Extensions     map[string]any
	Generated      *ActorEvent
	Verified       []ActorEvent
	Runtime        string
	Attestable     bool
	AttesterPath   string
}

// Link is a Markdown link resolved against the bundle.
type Link struct {
	Raw    string
	Target string
	Kind   string // url, bundle, external
}

// Options controls reading.
type Options struct {
	Now time.Time
}

// Load reads a bundle. An IO error opening the root is returned as an error.
// Malformed documents are reported as diagnostics; callers use Conformant.
func Load(root string, opt Options) (*Bundle, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("okf bundle: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("okf bundle: %s is not a directory", root)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if opt.Now.IsZero() {
		opt.Now = time.Now().UTC()
	}
	bundle := &Bundle{Root: root, URIPrefix: "kb://bundle"}
	base, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			if entry.IsDir() && path != root {
				return filepath.SkipDir
			}
			if !entry.IsDir() {
				return nil
			}
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if link, err := isEscapingSymlink(root, path); err != nil {
			return err
		} else if link {
			bundle.Diagnostics = append(bundle.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError,
				Message: "symlink resolves outside the bundle and was not read",
			})
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			return nil
		}
		file, err := base.Open(rel)
		if err != nil {
			return err
		}
		// Read one byte past the limit so an oversized file is reported, not
		// validated as if its truncated prefix were the whole file.
		body, err := io.ReadAll(io.LimitReader(file, MaxFileBytes+1))
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if len(body) > MaxFileBytes {
			bundle.Diagnostics = append(bundle.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError,
				Message: fmt.Sprintf("file is larger than %d bytes and was not read", MaxFileBytes),
			})
			return nil
		}
		if bytes.Contains(body, []byte{0}) {
			bundle.Diagnostics = append(bundle.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError, Message: "file is not UTF-8 text",
			})
			return nil
		}
		switch name {
		case "index.md":
			bundle.readIndex(rel, body)
		case "log.md":
			bundle.readLog(rel, body)
		default:
			bundle.readConcept(rel, path, body, opt.Now)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return bundle, nil
}

func (b *Bundle) readIndex(rel string, raw []byte) {
	fm, _, has := splitFrontmatter(string(raw))
	if rel != "index.md" {
		if has {
			b.Diagnostics = append(b.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError,
				Message: "a subdirectory index.md must not have frontmatter",
			})
		}
		return
	}
	if !has {
		return
	}
	meta, diags := parseFrontmatter(fm)
	for _, d := range diags {
		d.Path = rel
		b.Diagnostics = append(b.Diagnostics, d)
	}
	if meta == nil {
		return
	}
	b.Version = scalarString(meta["okf_version"])
	b.Title = scalarString(meta["title"])
	b.Description = scalarString(meta["description"])
	b.License = scalarString(meta["license"])
	if prefix := scalarString(meta["x-akf-uri-prefix"]); prefix != "" {
		b.URIPrefix = strings.TrimRight(prefix, "/")
	}
}

func (b *Bundle) readLog(rel string, raw []byte) {
	if _, _, has := splitFrontmatter(string(raw)); has {
		b.Diagnostics = append(b.Diagnostics, Diagnostic{
			Path: rel, Severity: SeverityError, Message: "log.md must not have frontmatter",
		})
		return
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		m := logDateHeadingRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if _, err := time.Parse("2006-01-02", m[1]); err != nil {
			b.Diagnostics = append(b.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError,
				Message: fmt.Sprintf("log date heading %q is not YYYY-MM-DD", m[1]),
			})
		}
	}
}

// ParseConcept reads one document that is not part of a bundle on disk, for
// example a proposed file in a pinned tree. It applies the same rules as Load.
// ok is false when the text is not a typed concept. Links resolve against an
// empty root and carry no meaning here.
func ParseConcept(rel string, raw []byte, now time.Time) (Concept, []Diagnostic, bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	b := &Bundle{URIPrefix: "kb://bundle"}
	b.readConcept(rel, rel, raw, now)
	if len(b.Concepts) == 0 {
		return Concept{}, b.Diagnostics, false
	}
	return b.Concepts[0], b.Diagnostics, true
}

func (b *Bundle) readConcept(rel, path string, raw []byte, now time.Time) {
	text := string(raw)
	fm, body, has := splitFrontmatter(text)
	if !has {
		if frontmatter.Opens(text) {
			b.Diagnostics = append(b.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityError, Message: "frontmatter is not closed",
			})
			return
		}
		if !allowedUntyped(filepath.Base(rel)) {
			b.Diagnostics = append(b.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityWarning, Message: "markdown file has no frontmatter and is not a concept",
			})
		}
		return
	}
	meta, diags := parseFrontmatter(fm)
	for _, d := range diags {
		d.Path = rel
		b.Diagnostics = append(b.Diagnostics, d)
	}
	if meta == nil {
		return
	}
	typ := scalarString(meta["type"])
	if typ == "" {
		// SKILL.md is an Agent Skills file. The skills package validates it.
		// OKF explicitly allows it in a bundle and does not treat it as a concept.
		if filepath.Base(rel) != "SKILL.md" {
			b.Diagnostics = append(b.Diagnostics, Diagnostic{
				Path: rel, Severity: SeverityWarning, Message: "frontmatter has no type; file is not a concept",
			})
		}
		return
	}
	concept := Concept{
		ID:          strings.TrimSuffix(rel, ".md"),
		Path:        rel,
		Type:        typ,
		Title:       scalarString(meta["title"]),
		Description: scalarString(meta["description"]),
		Body:        body,
		Resource:    scalarString(meta["resource"]),
		Tags:        stringList(meta["tags"]),
		Headings:    headings(body),
		Links:       links(b.Root, path, body),
		Extensions:  extensions(meta),
		Runtime:     scalarString(meta["runtime"]),
		Status:      "stable",
	}
	if concept.Title == "" {
		concept.Title = filepath.Base(concept.ID)
	}
	applyLifecycle(&concept, meta, rel, &b.Diagnostics)
	applyTrust(&concept, meta, rel, &b.Diagnostics)
	applySources(&concept, meta, rel, &b.Diagnostics)
	applyAliases(&concept, meta, rel, &b.Diagnostics)
	applyStale(&concept, meta, rel, now, &b.Diagnostics)
	if concept.Type == "Attested Computation" {
		applyAttestation(&concept, meta, rel, &b.Diagnostics)
	}
	b.Concepts = append(b.Concepts, concept)
}

func allowedUntyped(name string) bool {
	switch name {
	case "README.md", "AGENTS.md", "CONTRIBUTING.md", "SKILL.md":
		return true
	default:
		return false
	}
}

func applyLifecycle(c *Concept, meta map[string]any, rel string, diags *[]Diagnostic) {
	raw, ok := meta["status"]
	if !ok || raw == nil || raw == "" {
		c.Status = "stable"
	} else {
		status := scalarString(raw)
		switch status {
		case "draft", "stable", "deprecated":
			c.Status = status
		default:
			c.Status = status
			c.StatusUnknown = true
			*diags = append(*diags, Diagnostic{
				Path: rel, Severity: SeverityWarning,
				Message: fmt.Sprintf("status %q is not draft, stable, or deprecated; excluded from current knowledge", status),
			})
		}
	}
	if superseded, ok := meta["superseded_by"]; ok && scalarString(superseded) != "" {
		c.SupersededBy = scalarString(superseded)
		if c.Status != "deprecated" {
			*diags = append(*diags, Diagnostic{
				Path: rel, Severity: SeverityWarning,
				Message: "superseded_by is set without status deprecated",
			})
		}
	}
}

func applyTrust(c *Concept, meta map[string]any, rel string, diags *[]Diagnostic) {
	if raw, ok := meta["generated"]; ok && !isEmpty(raw) {
		event, ok := actorEvent(raw)
		if !ok || event.By == "" {
			*diags = append(*diags, Diagnostic{
				Path: rel, Severity: SeverityWarning, Message: "generated is missing by; ignored",
			})
		} else {
			c.Generated = &event
		}
	}
	if raw, ok := meta["verified"]; ok && !isEmpty(raw) {
		for _, item := range asList(raw) {
			event, ok := actorEvent(item)
			if !ok || event.By == "" || !event.At.Valid {
				*diags = append(*diags, Diagnostic{
					Path: rel, Severity: SeverityWarning, Message: "verified event missing by or at; ignored",
				})
				continue
			}
			c.Verified = append(c.Verified, event)
		}
	}
	c.TrustTier = trustTier(c.Generated, c.Verified)
}

func trustTier(generated *ActorEvent, verified []ActorEvent) string {
	var generatedAt time.Time
	if generated != nil && generated.At.Valid {
		generatedAt = generated.At.Time
	}
	human := false
	machine := false
	for _, event := range verified {
		if !event.At.Valid {
			continue
		}
		if generated != nil && generated.At.Valid && event.At.Time.Before(generatedAt) {
			continue
		}
		if strings.HasPrefix(event.By, "human:") {
			human = true
		} else {
			machine = true
		}
	}
	switch {
	case human:
		return "human-reviewed"
	case machine:
		return "machine-confirmed"
	default:
		return "unverified"
	}
}

// AliasesKey is the frontmatter key of a concept's aliases.
const AliasesKey = "x-akf-aliases"

// Alias bounds. They keep one concept from claiming an unbounded share of
// the title weight of the index.
const (
	MaxAliases     = 16
	MaxAliasLength = 80
)

// applyAliases reads x-akf-aliases: a list of short names. A value that is
// not a list of plain strings within the bounds is an error, so an alias is
// never indexed half-read. Duplicates (case-insensitive) and an alias equal
// to the title are dropped.
func applyAliases(c *Concept, meta map[string]any, rel string, diags *[]Diagnostic) {
	raw, ok := meta[AliasesKey]
	if !ok || isEmpty(raw) {
		return
	}
	list, ok := raw.([]any)
	if !ok {
		*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityError, Message: AliasesKey + " must be a list of strings"})
		return
	}
	if len(list) > MaxAliases {
		*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityError, Message: fmt.Sprintf("%s has more than %d entries", AliasesKey, MaxAliases)})
		return
	}
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(c.Title)): true}
	var out []string
	for _, item := range list {
		alias, ok := item.(string)
		alias = strings.TrimSpace(alias)
		if !ok || alias == "" || len(alias) > MaxAliasLength || strings.ContainsFunc(alias, unicode.IsControl) {
			*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityError, Message: fmt.Sprintf("%s entries must be non-empty single-line strings of at most %d bytes", AliasesKey, MaxAliasLength)})
			return
		}
		key := strings.ToLower(alias)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, alias)
	}
	c.Aliases = out
}

func applySources(c *Concept, meta map[string]any, rel string, diags *[]Diagnostic) {
	raw, ok := meta["sources"]
	if !ok || isEmpty(raw) {
		return
	}
	for _, item := range asList(raw) {
		entry, ok := item.(map[string]any)
		if !ok {
			*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityWarning, Message: "source entry is not a mapping; ignored"})
			continue
		}
		resource := scalarString(entry["resource"])
		src := Source{
			ID:       scalarString(entry["id"]),
			Resource: resource,
			Title:    scalarString(entry["title"]),
			Author:   scalarString(entry["author"]),
		}
		if resource == "" {
			src.Ignored = true
			*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityWarning, Message: "source entry missing resource; ignored"})
		}
		if n, ok := asInt(entry["usage_count"]); ok {
			src.UsageCount = &n
		}
		if lm, ok := entry["last_modified"]; ok && !isEmpty(lm) {
			src.LastModified = parseTimestamp(lm)
			if !src.LastModified.Valid {
				*diags = append(*diags, Diagnostic{Path: rel, Severity: SeverityWarning, Message: "source last_modified is not an RFC3339 instant or a date"})
			}
		}
		c.Sources = append(c.Sources, src)
	}
}

func applyStale(c *Concept, meta map[string]any, rel string, now time.Time, diags *[]Diagnostic) {
	raw, ok := meta["stale_after"]
	if !ok || isEmpty(raw) {
		return
	}
	ts := parseTimestamp(raw)
	if !ts.Valid {
		c.StaleMalformed = true
		c.Stale = true
		*diags = append(*diags, Diagnostic{
			Path: rel, Severity: SeverityWarning,
			Message: "stale_after is malformed and is not treated as fresh",
		})
		return
	}
	c.StaleAfter = ts.Time
	if !now.Before(ts.Time) {
		c.Stale = true
	}
}

func applyAttestation(c *Concept, meta map[string]any, rel string, diags *[]Diagnostic) {
	attester, _ := meta["attester"].(map[string]any)
	if attester != nil {
		c.AttesterPath = scalarString(attester["resource"])
	}
	if c.Runtime == "" || c.AttesterPath == "" {
		c.Attestable = false
		*diags = append(*diags, Diagnostic{
			Path: rel, Severity: SeverityWarning,
			Message: "attested computation has no runtime or attester; value must not be shown as attested",
		})
		return
	}
	c.Attestable = true
}

func splitFrontmatter(text string) (string, string, bool) { return frontmatter.Split(text) }

func parseFrontmatter(fm string) (map[string]any, []Diagnostic) {
	meta, problems := frontmatter.Parse(fm)
	if len(problems) == 0 {
		return meta, nil
	}
	out := make([]Diagnostic, 0, len(problems))
	for _, msg := range problems {
		out = append(out, Diagnostic{Severity: SeverityError, Message: msg})
	}
	return nil, out
}

var knownKeys = map[string]struct{}{
	"type": {}, "title": {}, "description": {}, "resource": {}, "tags": {},
	"sources": {}, "usage_window": {}, "generated": {}, "verified": {},
	"status": {}, "superseded_by": {}, "stale_after": {},
	"runtime": {}, "parameters": {}, "computation": {}, "executor": {}, "attester": {},
	"okf_version": {}, "license": {},
}

func extensions(meta map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range meta {
		if _, known := knownKeys[key]; known {
			continue
		}
		out[key] = value
	}
	return out
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

func stringList(v any) []string {
	if isEmpty(v) {
		return nil
	}
	switch t := v.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, item := range t {
			if s := scalarString(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		if s := scalarString(v); s != "" {
			return []string{s}
		}
		return nil
	}
}

func asList(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case nil:
		return nil
	default:
		return []any{t}
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(t)
		return n, err == nil
	default:
		return 0, false
	}
}

func isEmpty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	default:
		return false
	}
}

func actorEvent(v any) (ActorEvent, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return ActorEvent{}, false
	}
	event := ActorEvent{By: scalarString(m["by"])}
	if raw, ok := m["at"]; ok && !isEmpty(raw) {
		event.At = parseTimestamp(raw)
	}
	return event, true
}

func parseTimestamp(v any) Timestamp {
	switch t := v.(type) {
	case time.Time:
		return Timestamp{Time: t.UTC(), Raw: t.UTC().Format(time.RFC3339), Valid: true}
	case string:
		if ts, err := time.Parse(time.RFC3339, t); err == nil {
			return Timestamp{Time: ts.UTC(), Raw: t, Valid: true}
		}
		if d, err := time.Parse("2006-01-02", t); err == nil {
			midnight := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
			return Timestamp{Time: midnight, Raw: t, Valid: true}
		}
		return Timestamp{Raw: t}
	default:
		return Timestamp{Raw: scalarString(v)}
	}
}

// headingRE matches one ATX heading line. The separator is horizontal space
// only, so a bare "#" line never takes the next line as its title.
var headingRE = regexp.MustCompile(`^(#{1,6})[ \t]+(.+?)[ \t]*$`)

// logDateHeadingRE matches a "## <date>" heading of log.md.
var logDateHeadingRE = regexp.MustCompile(`^##\s+(\S+)\s*$`)

func headings(body string) []string {
	var out []string
	// Fenced code is not scanned: a shell "# comment" is not a heading.
	var fence sections.Fence
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if fence.Line(line) {
			continue
		}
		if match := headingRE.FindStringSubmatch(line); match != nil {
			out = append(out, strings.TrimSpace(match[2]))
		}
	}
	return out
}

func links(root, fromFile, body string) []Link {
	spans := LinkSpans(root, fromFile, body)
	if spans == nil {
		return nil
	}
	out := make([]Link, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Link)
	}
	return out
}

// LinkSpan is an inline Markdown link of a body with the byte offsets of the
// whole link, so a caller can tell which section it appears in.
type LinkSpan struct {
	Link
	Start, End int
}

// LinkSpans returns the inline links of body in order, resolved against the
// bundle root exactly as Concept.Links is. fromFile is the absolute path of
// the file the body was read from. It reads no file.
func LinkSpans(root, fromFile, body string) []LinkSpan {
	var out []LinkSpan
	for _, m := range sections.InlineLinkRE.FindAllStringSubmatchIndex(body, -1) {
		raw := body[m[2]:m[3]]
		target, kind := resolvePath(root, fromFile, raw)
		out = append(out, LinkSpan{Raw: raw, Target: target, Kind: kind, Start: m[0], End: m[1]})
	}
	return out
}

func resolvePath(root, fromFile, ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	if hash := strings.Index(ref, "#"); hash >= 0 {
		ref = ref[:hash]
	}
	if ref == "" {
		return "", "fragment"
	}
	if strings.Contains(ref, "://") {
		return ref, "url"
	}
	var joined string
	if after, ok := strings.CutPrefix(ref, "/"); ok {
		joined = filepath.Join(root, filepath.FromSlash(after))
	} else {
		joined = filepath.Join(filepath.Dir(fromFile), filepath.FromSlash(ref))
	}
	cleaned := filepath.Clean(joined)
	rel, err := filepath.Rel(root, cleaned)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return cleaned, "external"
	}
	return filepath.ToSlash(rel), "bundle"
}

func isEscapingSymlink(root, path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return false, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return true, nil
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return true, nil
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}
