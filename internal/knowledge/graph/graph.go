// Package graph derives the knowledge edges of one revision from its approved
// Git tree (ADR 0024). It is pure: it reads no file, no database, no clock and
// calls no model, so the index and any validator that calls it agree on the
// same tree.
//
// An edge is a fact a reviewer can see in Git: a Markdown link between two
// items, a superseded_by or x-akf-supersedes reference, or a deterministic
// claim (contract, configured pattern or declared claim) that two items make
// about the same entity. A claim a model proposed never makes an edge. An edge
// names its target by URI, never by row, so whether the target may be served
// is decided at read time by the visibility statement, not here.
package graph

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/sections"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

// Edge kinds. The schema's check constraint lists the same values.
const (
	// KindLinksTo is a Markdown link to another item of the tree that is not
	// one of the more specific kinds below.
	KindLinksTo = "links-to"
	// KindImplements is a link that crosses concept → skill or skill →
	// concept: "how to do it" next to "what is true".
	KindImplements = "implements"
	// KindReads is a concept's or skill's link to a data-access contract.
	KindReads = "reads"
	// KindSupersedes is written on the successor and names the item it
	// replaces. It is metadata only: expansion never follows it.
	KindSupersedes = "supersedes"
	// KindSharesEntity marks an item that makes a deterministic claim about
	// an entity another item of the same revision also makes a claim about.
	// Its target is the item itself and KeyDigest carries the entity key.
	KindSharesEntity = "shares-entity"
)

// Kinds lists every edge kind in a stable order.
var Kinds = []string{KindLinksTo, KindImplements, KindReads, KindSupersedes, KindSharesEntity}

// ValidKind reports whether k is an edge kind.
func ValidKind(k string) bool { return slices.Contains(Kinds, k) }

// MaxFragmentsPerTarget bounds the distinct sections of one target that the
// links of one section of an item name with a fragment. Context assembly takes
// at most two sections of an item, so a third could never enter a bundle, and a table of
// contents that names every heading of a page would otherwise spend the
// item's edges on one page. Further fragments to that page from the same
// section write no edge.
const MaxFragmentsPerTarget = 2

// MaxEdgesPerItem bounds the edges one item writes. Extra edges are dropped
// in the stable order of Derive and counted, so one large page cannot grow the
// table without bound.
const MaxEdgesPerItem = 64

// Item types an edge distinguishes. They are the index's item types.
const (
	typeConcept    = "concept"
	typeSkill      = "skill"
	typeDataAccess = "data-access"
)

// Edge is one outgoing edge of an item. Ordinal is its position among the
// item's edges and is stable for the same tree.
type Edge struct {
	Ordinal int
	Kind    string
	// Target is the URI of the item the edge points at. For shares-entity it
	// is the source item's own URI.
	Target string
	// SectionID is the section of the source item the edge was found in, or
	// "" for an edge from frontmatter or a claim.
	SectionID string
	// TargetSection is the section of the target a link's fragment points
	// at ("page.md#backoff"), resolved by sections.Anchor against the
	// target's body in the same tree. It is "" for a link with no fragment,
	// a fragment no heading of the target has, and every edge that is not a
	// link. Expansion then reads the target's leading sections instead.
	TargetSection string
	// KeyDigest is the entity key of a shares-entity edge, "" otherwise. It
	// is a digest of (domain, entity), never the text.
	KeyDigest string
}

// Graph is the edges of one revision, by source URI.
type Graph struct {
	Edges map[string][]Edge
	// Dropped counts, by source URI, the edges over MaxEdgesPerItem that were
	// not kept.
	Dropped map[string]int
	// Unresolved counts, by source URI, the links to an item whose fragment
	// names no heading of it. Such a link is kept as a link to the page.
	Unresolved map[string]int
}

// Options are the inputs of a derivation besides the tree.
type Options struct {
	// SectionBytes is the index's section size, so SectionID names the same
	// section the index stores. Zero is the default.
	SectionBytes int
	// Lifecycle is the workspace's lifecycle policy: its claim patterns and
	// the shares-entity stop-list.
	Lifecycle lifecycle.Policy
	// DataAccess is the workspace's data-access policy, used to read the
	// contract of a data-access page.
	DataAccess dataaccess.Policy
}

// node is one item of the tree with what its edges are derived from.
type node struct {
	uri, itemType string
	body          string
	links         []okf.LinkSpan
	supersedes    []string // URIs this item replaces
	successor     string   // URI of the item that replaces this one, or ""
	claim         claims.Item
}

// Derive returns the edges of every item of the tree. Items are concepts of
// bundle and the skills in loaded, with the URIs the index gives them.
func Derive(bundle *okf.Bundle, loaded []*skills.Skill, opt Options) Graph {
	prefix := bundle.URIPrefix
	if prefix == "" {
		prefix = "kb://bundle"
	}
	var nodes []*node
	byURI := map[string]*node{}
	for _, c := range bundle.Concepts {
		uri := prefix + "/" + c.ID
		n := &node{uri: uri, itemType: typeConcept, body: c.Body,
			links: okf.LinkSpans(bundle.Root, filepath.Join(bundle.Root, filepath.FromSlash(c.Path)), c.Body)}
		meta := lifecycle.FromConcept(c, uri)
		n.claim = claims.Item{URI: uri, Path: c.Path, ItemType: typeConcept, Body: c.Body, Meta: meta}
		if dataaccess.IsDataAccess(c) {
			n.itemType = typeDataAccess
			n.claim.ItemType = typeDataAccess
			if contract, has, findings := dataaccess.CheckConcept(c, nil, opt.DataAccess); has && len(dataaccess.Errors(findings)) == 0 {
				n.claim.Contract = &contract
			}
		}
		nodes = append(nodes, n)
		byURI[uri] = n
	}
	for _, s := range loaded {
		rel, err := filepath.Rel(bundle.Root, s.Dir)
		if err != nil {
			rel = s.Name
		}
		rel = filepath.ToSlash(rel)
		uri := prefix + "/" + rel
		n := &node{uri: uri, itemType: typeSkill, body: s.Body,
			links: okf.LinkSpans(bundle.Root, filepath.Join(s.Dir, "SKILL.md"), s.Body)}
		n.claim = claims.Item{URI: uri, Path: rel + "/SKILL.md", ItemType: typeSkill, Body: s.Body, Meta: lifecycle.Metadata{URI: uri, Scope: lifecycle.ScopeWorkspace}}
		nodes = append(nodes, n)
		byURI[uri] = n
	}
	// Supersession is written on the successor. Both directions of the
	// reference in Git are read: superseded_by on the old item and
	// x-akf-supersedes on the new one.
	resolve := func(ref string) string {
		id := lifecycle.NormalizeRef(ref, prefix)
		if id == "" {
			return ""
		}
		if _, ok := byURI[prefix+"/"+id]; ok {
			return prefix + "/" + id
		}
		return ""
	}
	for _, c := range bundle.Concepts {
		uri := prefix + "/" + c.ID
		if next := resolve(c.SupersededBy); next != "" && next != uri {
			byURI[next].supersedes = append(byURI[next].supersedes, uri)
			byURI[uri].successor = next
		}
		for _, ref := range lifecycle.FromConcept(c, uri).Supersedes {
			if old := resolve(ref); old != "" && old != uri {
				byURI[uri].supersedes = append(byURI[uri].supersedes, old)
			}
		}
	}
	keys := map[string][]string{} // URI -> entity key digests
	holders := map[string]int{}   // key digest -> items carrying it
	stop := stopList(opt.Lifecycle.GraphStopEntities)
	for _, n := range nodes {
		got, _ := claims.Extract(n.claim, opt.Lifecycle)
		ks := EntityKeys(got, stop)
		keys[n.uri] = ks
		for _, k := range ks {
			holders[k]++
		}
	}
	g := Graph{Edges: map[string][]Edge{}, Dropped: map[string]int{}, Unresolved: map[string]int{}}
	for _, n := range nodes {
		edges, repeats, unresolved := linkEdges(n, prefix, byURI, opt.SectionBytes)
		if unresolved > 0 {
			g.Unresolved[n.uri] = unresolved
		}
		olds := slices.Clone(n.supersedes)
		slices.Sort(olds)
		for _, old := range slices.Compact(olds) {
			edges = append(edges, Edge{Kind: KindSupersedes, Target: old})
		}
		for _, k := range keys[n.uri] {
			// A key only one item carries joins nothing, so it writes no row.
			if holders[k] > 1 {
				edges = append(edges, Edge{Kind: KindSharesEntity, Target: n.uri, KeyDigest: k})
			}
		}
		edges = append(edges, repeats...)
		if len(edges) > MaxEdgesPerItem {
			g.Dropped[n.uri] = len(edges) - MaxEdgesPerItem
			edges = edges[:MaxEdgesPerItem]
		}
		for i := range edges {
			edges[i].Ordinal = i
		}
		if len(edges) > 0 {
			g.Edges[n.uri] = edges
		}
	}
	return g
}

// linkEdges are the link edges of n. The first result has one edge per (kind,
// target, target section), in the order the links appear: two links to
// different sections of one page are two edges (up to MaxFragmentsPerTarget
// per target), two links to the same place are one. repeats are the links
// another section of n makes to a place already linked, or to a further
// section of a page, one per section and place. They say which text makes the
// link, which is what expansion ranks by, and come after every other edge of
// the item so that they are the first dropped at MaxEdgesPerItem.
//
// A link to an item that names its replacement (superseded_by) is a link to
// the replacement: the old item is never served, and the reference is as much
// in Git as the link. unresolved counts the links whose fragment names no
// heading of their target. A link that is a URL, leaves the bundle, points at
// a path that is not an item, or points at n itself writes no edge.
func linkEdges(n *node, prefix string, byURI map[string]*node, sectionBytes int) (edges, repeats []Edge, unresolved int) {
	if len(n.links) == 0 {
		return nil, nil, 0
	}
	secs := sections.Split(n.body, sectionBytes)
	targetSecs := map[string][]sections.Section{}
	seen := map[Edge]bool{}
	fragments := map[Edge]int{} // the link without its target section -> distinct sections named
	for _, l := range n.links {
		if l.Kind != "bundle" {
			continue
		}
		to := current(byURI[itemURI(prefix, l.Target)], byURI)
		if to == nil || to == n {
			continue
		}
		link := Edge{Kind: classify(n.itemType, to.itemType), Target: to.uri, SectionID: sectionAt(secs, l.Start)}
		pointed := ""
		if _, frag := sections.LinkPath(l.Raw); frag != "" {
			ts, ok := targetSecs[to.uri]
			if !ok {
				ts = sections.Split(to.body, sectionBytes)
				targetSecs[to.uri] = ts
			}
			var found bool
			if pointed, found = sections.Anchor(to.body, ts, frag); !found {
				unresolved++
			}
		}
		// place is the link from anywhere in n; edge is the link from this
		// section.
		place := Edge{Kind: link.Kind, Target: link.Target, TargetSection: pointed}
		edge := link
		edge.TargetSection = pointed
		if seen[edge] {
			continue
		}
		anywhere := Edge{Kind: link.Kind, Target: link.Target}
		if !seen[place] && (pointed == "" || fragments[anywhere] < MaxFragmentsPerTarget) {
			edges = append(edges, edge)
		} else if pointed == "" || fragments[link] < MaxFragmentsPerTarget {
			repeats = append(repeats, edge)
		} else {
			continue
		}
		if pointed != "" {
			if !seen[place] {
				fragments[anywhere]++
			}
			fragments[link]++
		}
		seen[place], seen[edge] = true, true
	}
	return edges, repeats, unresolved
}

// current is the item that stands for n today: n, or the end of its chain of
// replacements. A chain that loops has no current item, and n is returned.
func current(n *node, byURI map[string]*node) *node {
	if n == nil {
		return nil
	}
	seen := map[string]bool{}
	at := n
	for at.successor != "" {
		if seen[at.uri] {
			return n
		}
		seen[at.uri] = true
		at = byURI[at.successor]
	}
	return at
}

// itemURI maps a bundle-relative path to the URI of the item it would be: a
// skill directory for a SKILL.md, a concept for any other Markdown file.
func itemURI(prefix, rel string) string {
	rel = path.Clean(filepath.ToSlash(rel))
	switch {
	case path.Base(rel) == "SKILL.md" && path.Dir(rel) != ".":
		return prefix + "/" + path.Dir(rel)
	case strings.HasSuffix(rel, ".md"):
		return prefix + "/" + strings.TrimSuffix(rel, ".md")
	}
	return ""
}

func classify(from, to string) string {
	switch {
	case to == typeDataAccess && (from == typeConcept || from == typeSkill):
		return KindReads
	case (from == typeConcept && to == typeSkill) || (from == typeSkill && to == typeConcept):
		return KindImplements
	}
	return KindLinksTo
}

func sectionAt(secs []sections.Section, offset int) string {
	for _, s := range secs {
		if offset >= s.Start && offset < s.End {
			return s.ID
		}
	}
	return ""
}

// Origins whose claims may make an edge. A model's proposal is a lead without
// authority and never becomes retrieval behaviour.
var edgeOrigins = map[string]bool{claims.OriginContract: true, claims.OriginPattern: true, claims.OriginDeclared: true}

// EntityKeys returns the distinct entity key digests of an item's claims, in
// sorted order. Claims with any origin other than contract, pattern or
// declared, and entities on the stop-list, give no key.
func EntityKeys(cs []claims.KnowledgeClaim, stop map[string]bool) []string {
	var out []string
	for _, c := range cs {
		if !edgeOrigins[c.Origin] || c.Entity == "" || stopped(stop, c.Entity) {
			continue
		}
		out = append(out, KeyDigest(c.Domain, c.Entity))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// KeyDigest is the shares-entity key of (domain, entity).
func KeyDigest(domain, entity string) string {
	sum := sha256.Sum256([]byte("akf-graph/v1\n" + domain + "\n" + entity))
	return hex.EncodeToString(sum[:])
}

// stopList reads the lifecycle policy's shares-entity stop-list. An entry is
// an entity name, which is stopped in every domain. Entries are compared
// without regard to case.
func stopList(entries []string) map[string]bool {
	out := map[string]bool{}
	for _, e := range entries {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			out[e] = true
		}
	}
	return out
}

func stopped(stop map[string]bool, entity string) bool {
	return stop[strings.ToLower(entity)]
}
