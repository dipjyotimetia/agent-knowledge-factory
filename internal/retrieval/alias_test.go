package retrieval_test

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func aliasTree() map[string]string {
	files := ledgerTree()
	files["npp.md"] = page("New Payments Platform", owned+"x-akf-aliases: [NPP, Osko rail]\n",
		"# Cutoff\n\nReal-time payments settle continuously, with no batch cutoff.\n")
	files["batch.md"] = page("Batch settlement", owned, "# Cutoff\n\nDirect entry batches settle at the 4pm cutoff.\n")
	return files
}

// A query that names an item only by an alias finds it, in every mode, and a
// query that is the whole alias is an exact match that ranks it first.
func TestAliasesFindAnItemByAnotherName(t *testing.T) {
	r := newRig(t)
	r.install(aliasTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := t.Context()
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		e := r.engine(mode)
		for _, q := range []string{"NPP", "npp", "Osko rail", "NPP cutoff"} {
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: q})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Results) == 0 || res.Results[0].URI != "kb://t/npp" {
				t.Fatalf("%s %q: %v", mode, q, uris(res.Results))
			}
		}
	}
	// The whole-alias query is scored as an exact symbol.
	x, err := r.engine(retrieval.ModeSections).Explain(ctx, src, retrieval.ExplainRequest{Query: "Osko rail", Target: "kb://t/npp"})
	if err != nil || x.Verdict != retrieval.ExplainReturned || len(x.Sections) == 0 || x.Sections[0].ExactSymbols == 0 {
		t.Fatalf("explain alias: %+v %v", x, err)
	}
	// Aliases are not part of the result shape.
	res, err := r.engine(retrieval.ModeSections).Search(ctx, src, retrieval.SearchRequest{Query: "NPP"})
	if err != nil || len(res.Results[0].Aliases) == 0 {
		t.Fatalf("aliases were not read: %+v %v", res.Results, err)
	}
}

// An item without aliases ranks as before: a query sharing no word with it
// does not find it.
func TestAliasesAreOnlyTheItemsOwn(t *testing.T) {
	r := newRig(t)
	r.install(aliasTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	res, err := r.engine(retrieval.ModeSections).Search(t.Context(), src, retrieval.SearchRequest{Query: "NPP"})
	if err != nil {
		t.Fatal(err)
	}
	if contains(uris(res.Results), "kb://t/batch") {
		t.Fatalf("an item without the alias matched it: %v", uris(res.Results))
	}
}
