package retrieval_test

import (
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// targetTree is a hub that reaches four neighbours, one per way a path can
// point into a page: a link with a fragment, a link without one, a link whose
// fragment names no heading, and a shared entity. Every neighbour has three
// sections that share no word with the query, so only what a path points at
// can bring a section in.
func targetTree() map[string]string {
	three := func(title, a, b, c string) string {
		return page(title, owned, "# "+a+"\n\nAlpha "+a+" words.\n\n# "+b+"\n\nBravo "+b+" words.\n\n# "+c+"\n\nCharlie "+c+" words.\n")
	}
	return map[string]string{
		"hub.md": page("Settlement hub", owned, "# Hub\n\nThe settlement hub says deduplicate by `entryId`. "+
			"Read [cutoffs](cutoffs.md#late-cutoff), [limits](limits.md) and [windows](windows.md#nowhere).\n"),
		"cutoffs.md": three("Cutoffs", "Early cutoff", "Late cutoff", "Holiday cutoff"),
		"limits.md":  three("Limits", "Intro", "Detail", "Appendix"),
		"windows.md": three("Windows", "Opening", "Middle", "Closing"),
		"sibling.md": page("Sibling", owned, "# Key\n\nThe sibling says deduplicate by `entryId`.\n\n# More\n\nMore sibling words.\n"),
	}
}

func targetRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.pol = lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{{ID: "dedupe", Predicate: "dedupe-key", Subject: "ledger-entries",
		Pattern: "deduplicate by `([A-Za-z]+)`"}}}
	if err := r.pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	r.install(targetTree())
	return r
}

// A neighbours read returns what each path points at: the heading a link's
// fragment names, the leading sections of a page a link names without a
// fragment (also when the fragment names no heading), and the first section
// of an item that shares an entity. Nothing else of a neighbour is read
// unless it matches the query.
func TestNeighboursReadWhatTheLinkPointsAt(t *testing.T) {
	r := targetRig(t)
	svc := r.reader(retrieval.DefaultConfig())
	pool, err := svc.Published().SectionPool(t.Context(), r.ws, "", index.SectionQuery{Text: "settlement hub", Tsquery: "settlement | hub",
		Terms: []string{"settlement", "hub"}, Mode: "neighbours", URIs: []string{"kb://t/hub"}, Kinds: graph.Kinds})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	var cutoffVia []index.Via
	for _, h := range pool.Hits {
		got[h.URI] = append(got[h.URI], h.HeadingPath)
		if h.URI == "kb://t/cutoffs" {
			cutoffVia = h.Via
		}
	}
	for uri := range got {
		slices.Sort(got[uri])
	}
	want := map[string][]string{
		"kb://t/cutoffs": {"Late cutoff"},
		"kb://t/limits":  {"Detail", "Intro"},
		"kb://t/windows": {"Middle", "Opening"},
		"kb://t/sibling": {"Key"},
	}
	if len(got) != len(want) {
		t.Fatalf("neighbours %v, want %v", got, want)
	}
	for uri, w := range want {
		if !slices.Equal(got[uri], w) {
			t.Fatalf("%s: sections %v, want %v (all %v)", uri, got[uri], w, got)
		}
	}
	if len(cutoffVia) != 1 || cutoffVia[0].TargetSection == "" || cutoffVia[0].Kinds[0] != graph.KindLinksTo {
		t.Fatalf("the anchored path does not name its section: %+v", cutoffVia)
	}
	// The anchored edge names the section it resolved to, in the edge row.
	if n := r.count(`SELECT count(*) FROM knowledge_edges e JOIN knowledge_items ki ON (ki.workspace_id, ki.id) = (e.workspace_id, e.knowledge_item_id)
		WHERE e.workspace_id=$1 AND ki.uri='kb://t/hub' AND e.target_section_id <> ''`, r.ws); n != 1 {
		t.Fatalf("anchored edges %d, want 1 (the unresolved fragment stores none)", n)
	}
}

// In context assembly the section a link points at enters as related, the
// page a link names brings its opening and the next section, and the bundle
// stays within its bounds.
func TestContextExpansionBringsTheLinkedSection(t *testing.T) {
	r := targetRig(t)
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	b, err := graphEngine(1).Context(t.Context(), src, retrieval.ContextRequest{Query: "settlement hub"})
	if err != nil {
		t.Fatal(err)
	}
	if b.Items[0].URI != "kb://t/hub" || b.Items[0].Reason != retrieval.ReasonMatch {
		t.Fatalf("first item %+v", b.Items[0])
	}
	related := map[string][]string{}
	for _, it := range b.Items {
		if it.Reason == retrieval.ReasonRelated {
			related[it.URI] = append(related[it.URI], it.HeadingPath)
		}
	}
	if !slices.Equal(related["kb://t/cutoffs"], []string{"Late cutoff"}) {
		t.Fatalf("anchored link: %v", related)
	}
	if !slices.Equal(related["kb://t/limits"], []string{"Intro", "Detail"}) {
		t.Fatalf("link to the page: %v", related)
	}
	if !slices.Equal(related["kb://t/sibling"], []string{"Key"}) {
		t.Fatalf("shared entity: %v", related)
	}
	if len(b.Items) > 8 || b.BudgetUsed > b.TokenBudget {
		t.Fatalf("bounds: %d items, budget %d/%d", len(b.Items), b.BudgetUsed, b.TokenBudget)
	}
	// When another section of the page matches the query too, the section
	// the link points at still comes first for that page: it is what a
	// reviewer linked to.
	early, err := graphEngine(1).Context(t.Context(), src, retrieval.ContextRequest{Query: "settlement hub early"})
	if err != nil {
		t.Fatal(err)
	}
	var cut []string
	for _, it := range early.Items {
		if it.URI == "kb://t/cutoffs" {
			cut = append(cut, it.HeadingPath)
		}
	}
	if !slices.Equal(cut, []string{"Late cutoff", "Early cutoff"}) {
		t.Fatalf("pointed section not first: %v", cut)
	}
	// MaxRelated still bounds the neighbours, whatever each brings.
	e := graphEngine(1)
	e.Config.Graph.MaxRelated = 1
	one, err := e.Context(t.Context(), src, retrieval.ContextRequest{Query: "settlement hub"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, it := range one.Items {
		if it.Reason == retrieval.ReasonRelated {
			seen[it.URI] = true
		}
	}
	if len(seen) != 1 {
		t.Fatalf("max_related 1 took %v", seen)
	}
}
