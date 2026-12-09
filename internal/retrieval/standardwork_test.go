package retrieval_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

const standardURI = "kb://t/skills/standard-work"

func standardTree() map[string]string {
	tree := settlementTree()
	tree["skills/standard-work/SKILL.md"] = "---\nname: standard-work\ndescription: Rules every agent of the workspace follows.\nlicense: Apache-2.0\n---\n\n" +
		"# Rules\n\n- Cite the release of every answer.\n- Say when nothing supports an answer.\n- Never print a credential.\n"
	return tree
}

func standardEngine() retrieval.Engine {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.StandardWork.URI = standardURI
	return retrieval.Engine{Config: cfg}
}

func standardItems(b retrieval.ContextBundle) []retrieval.ContextItem {
	var out []retrieval.ContextItem
	for _, it := range b.Items {
		if it.Reason == retrieval.ReasonStandard {
			out = append(out, it)
		}
	}
	return out
}

// ADR 0025: standard work comes first, only on request, is charged to the
// budget, does not count as a citation of what answered and never makes a
// bundle with no supported text look like an answer.
func TestStandardWorkIsPrependedOnRequestAndChargedToTheBudget(t *testing.T) {
	r := newRig(t)
	r.install(standardTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := t.Context()
	e := standardEngine()

	plain, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "settlement rule ledger entry", TokenBudget: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if len(standardItems(plain)) != 0 {
		t.Fatal("standard work was sent without being asked for")
	}
	b, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "settlement rule ledger entry", TokenBudget: 4000, IncludeStandardWork: true})
	if err != nil {
		t.Fatal(err)
	}
	std := standardItems(b)
	if len(std) == 0 || b.Items[0].Reason != retrieval.ReasonStandard || b.Items[0].URI != standardURI || b.Status != retrieval.StatusOK {
		t.Fatalf("standard work is not first: %+v", b.Items)
	}
	if !b.UntrustedContent || b.Notice != retrieval.ContextNotice {
		t.Fatal("standard work is not labelled untrusted")
	}
	raw, _ := json.Marshal(b)
	if retrieval.Tokens(len(raw)) > b.TokenBudget || b.BudgetUsed <= plain.BudgetUsed {
		t.Fatalf("standard work was not charged: %d vs %d", b.BudgetUsed, plain.BudgetUsed)
	}
	for _, ref := range b.KnowledgeRefs() {
		if ref.URI == standardURI {
			t.Fatal("standard work is a knowledge reference")
		}
	}
	if len(b.KnowledgeRefs()) != len(plain.KnowledgeRefs()) {
		t.Fatalf("refs changed: %d vs %d", len(b.KnowledgeRefs()), len(plain.KnowledgeRefs()))
	}
	ranked := 0
	for _, it := range b.Items {
		if it.Reason != retrieval.ReasonStandard && it.Reason != retrieval.ReasonCaveat {
			ranked++
		}
	}
	if ranked == 0 {
		t.Fatal("no ranked section")
	}

	// A caller that narrowed the types still gets what it asked for.
	narrowed, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "settlement rule", Types: []string{"concept"}, TokenBudget: 4000, IncludeStandardWork: true})
	if err != nil || len(standardItems(narrowed)) == 0 {
		t.Fatalf("narrowed request: %+v %v", narrowed.Items, err)
	}

	// A query nothing supports is still no_answer, without the standard work.
	none, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "zebra quantum harmonica", TokenBudget: 4000, IncludeStandardWork: true})
	if err != nil || none.Status != retrieval.StatusNoAnswer || len(none.Items) != 0 {
		t.Fatalf("unsupported query: %+v %v", none, err)
	}

	// The smallest budget leaves it out whole, with a warning, never cut.
	warned := false
	for _, budget := range []int{256, 300, 400, 600} {
		small, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "settlement rule ledger entry", TokenBudget: budget, IncludeStandardWork: true})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(small)
		if retrieval.Tokens(len(raw)) > budget {
			t.Fatalf("budget %d exceeded", budget)
		}
		if got := len(standardItems(small)); got != 0 && got != len(std) {
			t.Fatalf("budget %d: standard work was cut to %d of %d sections", budget, got, len(std))
		}
		if len(standardItems(small)) == 0 && small.Status == retrieval.StatusOK && !contains(small.Warnings, "standard-work-omitted") {
			t.Fatalf("budget %d: omitted without a warning: %v", budget, small.Warnings)
		}
		warned = warned || contains(small.Warnings, "standard-work-omitted")
	}
	if !warned {
		t.Fatal("no budget left the standard work out")
	}
}

// Standard work is read through the one visibility statement: a withdrawn
// skill is not served, and an engine without it configured ignores the flag.
func TestStandardWorkFollowsVisibilityAndConfiguration(t *testing.T) {
	r := newRig(t)
	r.install(standardTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	req := retrieval.ContextRequest{Query: "settlement rule ledger entry", TokenBudget: 4000, IncludeStandardWork: true}

	off, err := r.engine(retrieval.ModeSections).Context(t.Context(), src, req)
	if err != nil || len(standardItems(off)) != 0 {
		t.Fatalf("unconfigured engine served standard work: %+v %v", off.Items, err)
	}
	r.withdraw(standardURI)
	b, err := standardEngine().Context(t.Context(), src, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(standardItems(b)) != 0 || b.Status != retrieval.StatusOK {
		t.Fatalf("withdrawn standard work served: %+v", b.Items)
	}
	for _, w := range b.Warnings {
		if strings.HasPrefix(w, "standard-work") {
			t.Fatalf("an unavailable skill warned: %v", b.Warnings)
		}
	}
}
