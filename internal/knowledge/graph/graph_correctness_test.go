package graph_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
)

// derive writes files as a bundle and returns its graph.
func derive(t *testing.T, files map[string]string) graph.Graph {
	t.Helper()
	root := t.TempDir()
	files["index.md"] = bundleIndex
	write(t, root, files)
	b, sk := load(t, root)
	return graph.Derive(b, sk, graph.Options{})
}

// targets lists "kind target" of an item's edges in order.
func targets(g graph.Graph, uri string) []string {
	var out []string
	for _, e := range g.Edges[uri] {
		out = append(out, e.Kind+" "+strings.TrimPrefix(e.Target, "kb://t/"))
	}
	return out
}

// An edge is a link a reader of the rendered page can follow. Example links
// in fenced code, a code span or an HTML comment are not, and neither is an
// escaped bracket.
func TestDeriveIgnoresLinksThatDoNotRender(t *testing.T) {
	g := derive(t, map[string]string{
		"a.md": page("A", "# One\n\nWrite `[x](code.md)` like this:\n\n```md\n[x](fenced.md)\n```\n\n<!-- [x](comment.md) -->\n\n"+
			"\\[x](escaped.md) and [real](real.md)."),
		"code.md": page("C", "x"), "fenced.md": page("F", "x"), "comment.md": page("M", "x"), "escaped.md": page("E", "x"), "real.md": page("R", "x"),
	})
	if got := targets(g, "kb://t/a"); !slices.Equal(got, []string{"links-to real"}) {
		t.Fatalf("edges %v", got)
	}
}

// Every link form a renderer follows makes an edge: reference links in their
// three spellings, link text that wraps or holds brackets, a target in angle
// brackets, any title quoting and percent-encoded paths.
func TestDeriveReadsEveryLinkForm(t *testing.T) {
	g := derive(t, map[string]string{
		"a.md": page("A", "# One\n\n[full][Ref One], [collapsed][] and [shortcut].\n\nThe [wrapped\ntext](wrap.md), [a [nested] one](nest.md), "+
			"[angle](<with space.md>), [title](title.md 'T') and [encoded](enc%20oded.md).\n\n"+
			"[ref one]: full.md\n[collapsed]: collapsed.md \"T\"\n[shortcut]: <shortcut.md>\n"),
		"full.md": page("1", "x"), "collapsed.md": page("2", "x"), "shortcut.md": page("3", "x"), "wrap.md": page("4", "x"), "nest.md": page("5", "x"),
		"with space.md": page("6", "x"), "title.md": page("7", "x"), "enc oded.md": page("8", "x"),
	})
	want := []string{"links-to full", "links-to collapsed", "links-to shortcut", "links-to wrap", "links-to nest", "links-to with space",
		"links-to title", "links-to enc oded"}
	if got := targets(g, "kb://t/a"); !slices.Equal(got, want) {
		t.Fatalf("edges %v\nwant  %v", got, want)
	}
}

// A link to a page that names its replacement leads to the replacement: the
// old page is never served, so its edge would silently lead nowhere. A chain
// is followed to its end, a cycle or a dangling reference is not followed,
// and a page that links to what it replaced gets no edge to itself.
func TestDeriveFollowsSupersededTargets(t *testing.T) {
	old := func(next string) string {
		return "---\ntype: Reference\ntitle: Old\nstatus: deprecated\nsuperseded_by: " + next + "\n---\n\nold\n"
	}
	g := derive(t, map[string]string{
		"a.md":      page("A", "See [v1](v1.md#limits), [loop](loop1.md) and [gone](gone.md)."),
		"v1.md":     old("/v2.md"),
		"v2.md":     old("kb://t/v3"),
		"v3.md":     page("V3", "# Intro\n\nReplaces [v2](v2.md).\n\n# Limits\n\nNow."),
		"loop1.md":  old("/loop2.md"),
		"loop2.md":  old("/loop1.md"),
		"gone.md":   old("/missing.md"),
		"other.md":  page("Other", "x"),
		"linker.md": page("Linker", "[v3](v3.md)"),
	})
	got := g.Edges["kb://t/a"]
	if len(got) == 0 || got[0].Target != "kb://t/v3" || !strings.HasPrefix(got[0].TargetSection, "s1-") {
		t.Fatalf("superseded link: %+v", got)
	}
	for _, e := range g.Edges["kb://t/v3"] {
		if e.Kind != graph.KindSupersedes {
			t.Fatalf("the successor has an edge to %s", e.Target)
		}
	}
}

// The section an edge was found in is what tells expansion that the text an
// agent reads makes the link. A page that links to one target from two
// sections keeps both, and a table of contents in one section does not use up
// the fragments another section names.
func TestDeriveKeepsEachSectionsOwnLinks(t *testing.T) {
	g := derive(t, map[string]string{
		"a.md": page("A", "# Contents\n\n[one](b.md#one), [two](b.md#two), [three](b.md#three) and [c](c.md).\n\n"+
			"# Retry\n\nSee [three](b.md#three) and [c](c.md)."),
		"b.md": page("B", "# One\n\n1\n\n# Two\n\n2\n\n# Three\n\n3\n"),
		"c.md": page("C", "x"),
	})
	var got []string
	for _, e := range g.Edges["kb://t/a"] {
		at := "-"
		if e.TargetSection != "" {
			at = e.TargetSection[:2]
		}
		got = append(got, fmt.Sprintf("%s>%s#%s", e.SectionID[:2], strings.TrimPrefix(e.Target, "kb://t/"), at))
	}
	// The first link to each place keeps its order; a repeat from another
	// section comes after every other edge, so it is the first dropped at the
	// per-item limit.
	want := []string{"s0>b#s0", "s0>b#s1", "s0>c#-", "s1>b#s2", "s1>c#-"}
	if !slices.Equal(got, want) {
		t.Fatalf("edges %v, want %v", got, want)
	}
}

// A heading that holds a link or emphasis has the anchor of its rendered
// text.
func TestDeriveResolvesAnchorsOfFormattedHeadings(t *testing.T) {
	g := derive(t, map[string]string{
		"a.md": page("A", "[l](b.md#the-field-list), [e](b.md#an-important-rule)."),
		"b.md": page("B", "# Intro\n\nx\n\n# The [field list](c.md)\n\ny\n\n# An _important_ **rule**\n\nz\n"),
		"c.md": page("C", "x"),
	})
	es := g.Edges["kb://t/a"]
	if len(es) != 2 || !strings.HasPrefix(es[0].TargetSection, "s1-") || !strings.HasPrefix(es[1].TargetSection, "s2-") {
		t.Fatalf("anchors %+v unresolved %v", es, g.Unresolved)
	}
}

// The first link to a second section of a page keeps its place in the order
// even when another section repeated the link to the first one: only repeats
// go last, where the edge limit drops them.
func TestDeriveCountsARepeatedFragmentOnce(t *testing.T) {
	g := derive(t, map[string]string{
		"a.md": page("A", "# P\n\n[one](b.md#one)\n\n# Q\n\n[one](b.md#one)\n\n# R\n\n[two](b.md#two) and [c](c.md)"),
		"b.md": page("B", "# One\n\n1\n\n# Two\n\n2\n"),
		"c.md": page("C", "x"),
	})
	if got := targets(g, "kb://t/a"); !slices.Equal(got, []string{"links-to b", "links-to b", "links-to c", "links-to b"}) {
		t.Fatalf("edges %v", got)
	}
}
