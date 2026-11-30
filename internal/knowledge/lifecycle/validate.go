package lifecycle

import (
	"sort"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

// Finding is one validation result. Code is stable and Message is fixed text:
// a finding never echoes a value from the document.
type Finding struct {
	Path     string
	Code     string
	Severity okf.Severity
	Message  string
}

// Diagnostic converts a finding for the OKF reports.
func (f Finding) Diagnostic() okf.Diagnostic {
	return okf.Diagnostic{Path: f.Path, Severity: f.Severity, Message: "[" + f.Code + "] " + f.Message}
}

// Item is one concept or skill of a candidate tree. New is true for a file the
// baseline release does not have. Only new items must be complete: a legacy
// item is migrated by a reviewed pull request, not rejected for its age.
type Item struct {
	Path    string
	URI     string
	Skill   bool
	New     bool
	Meta    Metadata
	Concept okf.Concept
}

// CheckOptions configure Check.
type CheckOptions struct {
	Policy Policy
	// Authoritative reports whether a cited resource resolves to a registered
	// source that the registry classifies as contract or policy. Nil skips the
	// authority check and keeps the presence check.
	Authoritative func(resource string) bool
}

// Check validates the lifecycle metadata of a whole tree. Structural problems
// are errors for every item: a malformed validity interval, a dangling or
// cyclic supersedes reference, a duplicate stable URI or id, an unreadable
// scope, a declared claim whose quote is not in the item. Missing completeness
// (owner, a source for a declared claim, an authoritative source) is an error
// for a new item when the operator configured a lifecycle policy, and a
// warning otherwise and for legacy items.
func Check(items []Item, opt CheckOptions) []Finding {
	var out []Finding
	add := func(it Item, code string, sev okf.Severity, msg string) {
		out = append(out, Finding{Path: it.Path, Code: code, Severity: sev, Message: msg})
	}
	incomplete := func(it Item) okf.Severity {
		if it.New && opt.Policy.Configured {
			return okf.SeverityError
		}
		return okf.SeverityWarning
	}
	byURI := map[string][]int{}
	byID := map[string][]int{}
	for i, it := range items {
		byURI[it.URI] = append(byURI[it.URI], i)
		if it.Meta.StableID != "" {
			byID[it.Meta.StableID] = append(byID[it.Meta.StableID], i)
		}
	}
	dup := func(groups map[string][]int, what string) {
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if len(groups[k]) > 1 {
				for _, i := range groups[k] {
					add(items[i], "duplicate-"+what, okf.SeverityError, "another item has the same stable "+what)
				}
			}
		}
	}
	dup(byURI, "uri")
	dup(byID, "id")
	for _, it := range items {
		if it.Skill {
			continue
		}
		for _, p := range it.Meta.Problems {
			add(it, p, okf.SeverityError, "a lifecycle field is malformed")
		}
		if opt.Policy.OwnerFor(it.Meta, it.Path) == "" {
			add(it, "owner-missing", incomplete(it), "the item has no owner")
		}
		if len(it.Meta.Claims) > 0 {
			validClaims(it, opt, add, incomplete(it))
		}
	}
	supersedes(items, byURI, add)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Code < out[j].Code
	})
	return out
}

func validClaims(it Item, opt CheckOptions, add func(Item, string, okf.Severity, string), sev okf.Severity) {
	var resources []string
	for _, s := range it.Concept.Sources {
		if !s.Ignored && s.Resource != "" {
			resources = append(resources, s.Resource)
		}
	}
	if len(resources) == 0 {
		add(it, "claim-source-missing", sev, "a declared claim needs a cited source")
	} else if opt.Authoritative != nil {
		ok := false
		for _, r := range resources {
			ok = ok || opt.Authoritative(r)
		}
		if !ok {
			add(it, "claim-authority-missing", sev, "no cited source is a registered authoritative source")
		}
	}
	for _, c := range it.Meta.Claims {
		if !strings.Contains(it.Concept.Body, c.Quote) {
			add(it, "claim-quote-missing", okf.SeverityError, "a declared claim quote is not in the item")
			break
		}
	}
}

// NormalizeRef reduces a supersedes reference to a concept id: a kb:// URI, a
// path or an id all name the same thing.
func NormalizeRef(ref, prefix string) string {
	ref = strings.TrimSpace(ref)
	ref = strings.TrimPrefix(ref, strings.TrimRight(prefix, "/")+"/")
	ref = strings.TrimPrefix(ref, "/")
	return strings.TrimSuffix(ref, ".md")
}

func supersedes(items []Item, byURI map[string][]int, add func(Item, string, okf.Severity, string)) {
	byID := map[string]int{}
	for i, it := range items {
		if !it.Skill {
			byID[strings.TrimSuffix(it.Path, ".md")] = i
		}
	}
	prefix := ""
	for _, it := range items {
		if it.URI != "" {
			trimmed := strings.TrimSuffix(it.URI, "/"+strings.TrimSuffix(it.Path, ".md"))
			prefix = trimmed
			break
		}
	}
	edges := map[int][]int{}
	for i, it := range items {
		for _, ref := range it.Meta.Supersedes {
			j, ok := byID[NormalizeRef(ref, prefix)]
			if !ok {
				if idx, hit := byURI[ref]; hit && len(idx) == 1 {
					j, ok = idx[0], true
				}
			}
			if !ok {
				add(it, "dangling-supersedes", okf.SeverityError, "a superseded item is not in the tree")
				continue
			}
			edges[i] = append(edges[i], j)
		}
	}
	const (
		white = iota
		grey
		black
	)
	color := make([]int, len(items))
	var visit func(int) bool
	reported := map[int]bool{}
	visit = func(n int) bool {
		color[n] = grey
		for _, m := range edges[n] {
			if color[m] == grey || (color[m] == white && visit(m)) {
				if !reported[n] {
					reported[n] = true
					add(items[n], "supersedes-cycle", okf.SeverityError, "supersedes references form a cycle")
				}
				color[n] = black
				return true
			}
		}
		color[n] = black
		return false
	}
	for i := range items {
		if color[i] == white {
			visit(i)
		}
	}
}

// Errors returns the error findings.
func Errors(in []Finding) []Finding {
	var out []Finding
	for _, f := range in {
		if f.Severity == okf.SeverityError {
			out = append(out, f)
		}
	}
	return out
}

// BundleItems builds the items of a loaded bundle for Check. skillDirs are the
// bundle-relative directories of its Agent Skills, which share the URI space.
// isNew says whether a concept path is absent from the baseline release; nil
// means no item is new.
func BundleItems(b *okf.Bundle, skillDirs []string, isNew func(path string) bool) []Item {
	prefix := b.URIPrefix
	if prefix == "" {
		prefix = "kb://bundle"
	}
	items := make([]Item, 0, len(b.Concepts)+len(skillDirs))
	for _, c := range b.Concepts {
		uri := prefix + "/" + c.ID
		items = append(items, Item{Path: c.Path, URI: uri, New: isNew != nil && isNew(c.Path), Meta: FromConcept(c, uri), Concept: c})
	}
	for _, rel := range skillDirs {
		items = append(items, Item{Path: rel, URI: prefix + "/" + rel, Skill: true})
	}
	return items
}
