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
