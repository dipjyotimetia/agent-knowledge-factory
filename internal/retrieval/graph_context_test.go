package retrieval_test

import (
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// relationalTree has a concept that matches "ledger replay" and links to a
// contract page and a skill that share no word with the query.
func relationalTree() map[string]string {
	return map[string]string{
		"replay.md": page("Ledger replay", owned, "# Replay\n\nReplay the ledger in order. The field list is in [fields](fields.md) "+
			"and the steps are in [the procedure](skills/redrive/SKILL.md).\n"),
		"fields.md": page("Posting schema", owned, "# Schema\n\nEach posting carries postingId and amountMinor.\n\n# Caveats\n\nNever reuse a postingId.\n"),
		"other.md":  page("Unrelated page", owned, "# Topic\n\nNothing about it here.\n"),
		"skills/redrive/SKILL.md": "---\nname: redrive\ndescription: Redrive postings. Use when a posting run stopped.\n---\n\n" +
			"# Procedure\n\n1. Stop the consumer.\n2. Redrive from the last offset.\n",
	}
}

func graphEngine(weight float64) retrieval.Engine {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.Graph = retrieval.GraphConfig{Weight: weight}
	return retrieval.Engine{Config: cfg}
}

func reasons(b retrieval.ContextBundle) map[string]string {
	out := map[string]string{}
	for _, it := range b.Items {
		if _, ok := out[it.URI]; !ok {
			out[it.URI] = it.Reason
		}
	}
	return out
}

// With expansion on, the contract page and the procedure the matched concept
// links to enter the bundle as related, after every match, with the edge kind
// and the seed in their citation, and the contract's caveat comes with it.
// The skill, which the references path would also reach, is taken once, as
// related, because expansion runs first.
func TestContextExpansionAddsRelatedAfterMatches(t *testing.T) {
	r := newRig(t)
	r.install(relationalTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	req := retrieval.ContextRequest{Query: "ledger replay order"}
	off, err := graphEngine(0).Context(t.Context(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	// Off: the match, and the skill its text links to through the existing
	// references path. The contract page is not reached.
	if got := reasons(off); len(got) != 2 || got["kb://t/replay"] != retrieval.ReasonMatch || got["kb://t/skills/redrive"] != retrieval.ReasonReferenced {
		t.Fatalf("off: %v", got)
	}
	on, err := graphEngine(1).Context(t.Context(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	got := reasons(on)
	if got["kb://t/replay"] != retrieval.ReasonMatch || got["kb://t/fields"] != retrieval.ReasonRelated ||
		got["kb://t/skills/redrive"] != retrieval.ReasonRelated || got["kb://t/other"] != "" {
		t.Fatalf("on: %v", got)
	}
	if on.Items[0].Reason != retrieval.ReasonMatch {
		t.Fatalf("a related item came before a match: %+v", on.Items[0])
	}
	kinds := map[string]string{}
	caveat := false
	for i, it := range on.Items {
		c := on.Citations[i]
		switch it.Reason {
		case retrieval.ReasonRelated:
			if c.SeedURI != "kb://t/replay" {
				t.Fatalf("related citation %+v", c)
			}
			kinds[it.URI] = c.EdgeKind
		default:
			if c.EdgeKind != "" || c.SeedURI != "" {
				t.Fatalf("a %s citation carries edge fields: %+v", it.Reason, c)
			}
		}
		if it.Reason == retrieval.ReasonCaveat && it.URI == "kb://t/fields" {
			caveat = true
		}
	}
	if kinds["kb://t/fields"] != "links-to" || kinds["kb://t/skills/redrive"] != "implements" || !caveat {
		t.Fatalf("kinds %v caveat %v", kinds, caveat)
	}
	if on.BudgetUsed > on.TokenBudget || slices.Contains(on.Warnings, "graph-index-incomplete") {
		t.Fatalf("budget %d/%d warnings %v", on.BudgetUsed, on.TokenBudget, on.Warnings)
	}
	// The same expansion through an evaluation reader bound to a candidate.
	cand := r.candidate(r.stager(), relationalTree())
	ev, err := graphEngine(1).Context(t.Context(), retrieval.EvaluationSource(cand), req)
	if err != nil {
		t.Fatal(err)
	}
	if g := reasons(ev); g["kb://t/fields"] != retrieval.ReasonRelated {
		t.Fatalf("candidate: %v", g)
	}
}

// Related items only take budget matches left, are bounded by max_related,
// and a release without edges says graph-index-incomplete instead of
// silently adding nothing.
func TestContextExpansionBoundsAndIncompleteIndex(t *testing.T) {
	r := newRig(t)
	r.install(relationalTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	req := retrieval.ContextRequest{Query: "ledger replay order"}
	e := graphEngine(1)
	e.Config.Graph.MaxRelated = 1
	one, err := e.Context(t.Context(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, reason := range reasons(one) {
		if reason == retrieval.ReasonRelated {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("max_related 1 gave %d related items: %v", n, reasons(one))
	}
	// A budget that only fits the match leaves no room for a neighbour.
	small, err := graphEngine(1).Context(t.Context(), src, retrieval.ContextRequest{Query: req.Query, TokenBudget: retrieval.MinTokenBudget})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range small.Items {
		if it.Reason == retrieval.ReasonRelated && reasons(small)["kb://t/replay"] != retrieval.ReasonMatch {
			t.Fatalf("a related item displaced the match: %v", reasons(small))
		}
	}
	r.exec(`DELETE FROM knowledge_edges WHERE workspace_id=$1`, r.ws)
	empty, err := graphEngine(1).Context(t.Context(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(empty.Warnings, "graph-index-incomplete") {
		t.Fatalf("warnings %v", empty.Warnings)
	}
	if g := reasons(empty); g["kb://t/fields"] != "" || g["kb://t/skills/redrive"] != retrieval.ReasonReferenced {
		t.Fatalf("expansion added items without edges: %v", g)
	}
}
