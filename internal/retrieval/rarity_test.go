package retrieval_test

import (
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// rarityTree is a corpus where "payment" and "key" are common and
// "idempotency" is in one page only.
func rarityTree() map[string]string {
	files := map[string]string{
		"retry.md": page("Retry rules", owned, "# Retry\n\nReuse the idempotency token when a request is retried.\n"),
	}
	for i := range 20 {
		files[fmt.Sprintf("p%02d.md", i)] = page(fmt.Sprintf("Payment flow %02d", i), owned,
			fmt.Sprintf("# Flow\n\nPayment %02d is signed with the account key before it is sent.\n", i))
	}
	return files
}

// With uniform coverage the one page that holds the rare word of the query is
// below MinCoverage and the common pages come back. With rarity weighting it
// comes first, and the pages that only repeat common words still come back
// after it: eligibility never drops what uniform coverage admits.
func TestRarityCoverageFindsTheRareWord(t *testing.T) {
	r := newRig(t)
	r.install(rarityTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := t.Context()
	query := "payment idempotency key"

	uniform := r.engine(retrieval.ModeSections)
	res, err := uniform.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	if contains(uris(res.Results), "kb://t/retry") {
		t.Fatalf("uniform coverage already finds the rare page: %v", uris(res.Results))
	}
	x, err := uniform.Explain(ctx, src, retrieval.ExplainRequest{Query: query, Target: "kb://t/retry"})
	if err != nil || x.Verdict != retrieval.ExplainNotEligible {
		t.Fatalf("explain under uniform coverage: %+v %v", x, err)
	}

	rare := uniform
	rare.Config.CoverageWeighting = retrieval.CoverageRarity
	got, err := rare.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Results) < 2 || got.Results[0].URI != "kb://t/retry" {
		t.Fatalf("rarity weighting: %v", uris(got.Results))
	}
	// Deterministic, and the same in a context bundle.
	again, err := rare.Search(ctx, src, retrieval.SearchRequest{Query: query})
	if err != nil || join(uris(again.Results)) != join(uris(got.Results)) {
		t.Fatalf("rarity ranking is not deterministic: %v vs %v", uris(again.Results), uris(got.Results))
	}
	b, err := rare.Context(ctx, src, retrieval.ContextRequest{Query: query})
	if err != nil || len(b.Items) == 0 || b.Items[0].URI != "kb://t/retry" {
		t.Fatalf("rarity context: %+v %v", b.Items, err)
	}
	x, err = rare.Explain(ctx, src, retrieval.ExplainRequest{Query: query, Target: "kb://t/retry"})
	if err != nil || x.Verdict != retrieval.ExplainReturned || x.Rank != 1 || len(x.Sections) == 0 || x.Sections[0].Coverage <= 0.5 {
		t.Fatalf("explain under rarity: %+v %v", x, err)
	}
	// A query whose distinctive word no page holds still finds nothing.
	none, err := rare.Search(ctx, src, retrieval.SearchRequest{Query: "payment chargeback reversal"})
	if err != nil || len(none.Results) != 0 {
		t.Fatalf("a query about an absent word: %v %v", uris(none.Results), err)
	}
}

// Term statistics count only what the read may see: a withdrawn page does not
// make a word common.
func TestRarityCountsOnlyVisibleSections(t *testing.T) {
	r := newRig(t)
	files := rarityTree()
	for i := range 20 {
		files[fmt.Sprintf("old%02d.md", i)] = page(fmt.Sprintf("Old token note %02d", i), owned,
			fmt.Sprintf("# Old\n\nThe idempotency token %02d of the legacy gateway.\n", i))
	}
	r.install(files)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := r.engine(retrieval.ModeSections)
	e.Config.CoverageWeighting = retrieval.CoverageRarity
	query := "payment idempotency key"
	before, err := e.Search(t.Context(), src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		r.withdraw(fmt.Sprintf("kb://t/old%02d", i))
	}
	after, err := e.Search(t.Context(), src, retrieval.SearchRequest{Query: query})
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Results) == 0 || after.Results[0].URI != "kb://t/retry" {
		t.Fatalf("after withdrawal: %v (before %v)", uris(after.Results), uris(before.Results))
	}
	for _, u := range uris(after.Results) {
		if len(u) > 10 && u[:10] == "kb://t/old" {
			t.Fatalf("a withdrawn page was served: %s", u)
		}
	}
}
