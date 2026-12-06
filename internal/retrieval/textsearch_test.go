package retrieval_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// retrieval.text_search_config is applied at index time and at query time.
// english stems "retried" and "retry" to one lexeme; simple does not stem, so
// under simple only the exact word matches. Both the stored section vectors
// and the item vectors follow the setting.
func TestTextSearchConfigAppliesAtIndexAndQueryTime(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{"a.md": page("Ledger payments", owned, "## Rule\n\nFailed ledger payments are retried nightly.")}
	for _, tc := range []struct {
		config        string
		stemmed, word bool
	}{{"", true, true}, {"simple", false, true}} {
		r := newRig(t)
		cfg := retrieval.DefaultConfig()
		cfg.Mode = retrieval.ModeSections
		cfg.TextSearchConfig = tc.config
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		// The release is indexed with the setting, as a publication does.
		stager := r.stager()
		cfg.Apply(stager)
		r.installWith(stager, files)
		svc := r.reader(cfg)
		e := retrieval.Engine{Config: cfg}
		src := retrieval.PublishedSource(svc, r.ws)
		for query, want := range map[string]bool{"retry": tc.stemmed, "retried": tc.word} {
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: query})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(res.Results) > 0; got != want {
				t.Fatalf("config %q, section search %q: found=%v want %v", tc.config, query, got, want)
			}
			hits, _, err := src.Items(ctx, query, index.Filter{}, 5, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(hits) > 0; got != want {
				t.Fatalf("config %q, item search %q: found=%v want %v", tc.config, query, got, want)
			}
		}
		want := map[string]string{"": "english", "simple": "simple"}[tc.config]
		if n, all := r.count(`SELECT count(*) FROM knowledge_sections WHERE workspace_id=$1 AND search_config=$2`, r.ws, want),
			r.count(`SELECT count(*) FROM knowledge_sections WHERE workspace_id=$1`, r.ws); n == 0 || n != all {
			t.Fatalf("%d of %d sections record config %q", n, all, want)
		}
	}
}

// A section row whose stored vectors were never filled (an upgrade whose
// migration role could not backfill under row-level security) ranks exactly
// as a filled one: the read falls back to the generated english vector plus
// the item title and description, which is what it computed before 034.
func TestUnfilledMatchVectorsRankAsBefore(t *testing.T) {
	ctx := context.Background()
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc := r.reader(cfg)
	src := retrieval.PublishedSource(svc, r.ws)
	e := retrieval.Engine{Config: cfg}
	run := func() []string {
		var out []string
		for _, c := range b.Cases {
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: c.Query, Type: c.Type, Domain: c.Domain, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, join(uris(res.Results))+"|"+join(sectionIDs(res.Results)))
		}
		return out
	}
	filled := run()
	r.exec(`UPDATE knowledge_sections SET search_document = NULL, search_section = NULL, search_config = NULL WHERE workspace_id = $1`, r.ws)
	if n := r.count(`SELECT count(*) FROM knowledge_sections WHERE workspace_id=$1 AND search_document IS NOT NULL`, r.ws); n != 0 {
		t.Fatalf("%d rows still filled", n)
	}
	unfilled := run()
	for i := range filled {
		if filled[i] != unfilled[i] {
			t.Fatalf("case %s ranks differently without stored vectors:\n%s\n%s", b.Cases[i].ID, filled[i], unfilled[i])
		}
	}
}
