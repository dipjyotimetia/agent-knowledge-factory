package retrieval_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// Explain reports the stage that lost a target, with the same ranking Search
// uses, for each verdict it can give.
func TestExplainNamesTheStageThatLostTheTarget(t *testing.T) {
	r := newRig(t)
	files := ledgerTree()
	// Twelve items that match "settlement window cutoff" fully, ahead of
	// "late.md", which also matches but ranks behind them.
	for i := range 12 {
		files[fmt.Sprintf("win%02d.md", i)] = page(fmt.Sprintf("Settlement window cutoff %02d", i), owned,
			fmt.Sprintf("# Window\n\nThe settlement window cutoff for batch %02d is noon.\n", i))
	}
	files["late.md"] = page("Late batches", owned, "# Late\n\nA settlement batch that misses the window waits a day.\n")
	r.install(files)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := r.engine(retrieval.ModeSections)
	ctx := t.Context()

	for _, tc := range []struct {
		name, query, target string
		limit               int
		want                string
	}{
		{"returned", "KAFKA_VALUE_FORMAT", "kb://t/outbox", 0, retrieval.ExplainReturned},
		{"below the limit", "settlement window cutoff", "kb://t/late", 5, retrieval.ExplainBelowLimit},
		// outbox.md holds one word of the four: below MinCoverage.
		{"not eligible", "retail daily limit outbox", "kb://t/outbox", 0, retrieval.ExplainNotEligible},
		{"not in the pool", "KAFKA_VALUE_FORMAT", "kb://t/limits", 0, retrieval.ExplainNotInPool},
		{"not visible", "KAFKA_VALUE_FORMAT", "kb://t/nowhere", 0, retrieval.ExplainNotVisible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, err := e.Explain(ctx, src, retrieval.ExplainRequest{Query: tc.query, Target: tc.target, Limit: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			if x.Verdict != tc.want {
				t.Fatalf("verdict %q, want %q: %+v", x.Verdict, tc.want, x)
			}
			if x.ReleaseSHA == "" || x.RankingVersion != retrieval.RankingVersion || x.Mode != string(retrieval.ModeSections) {
				t.Fatalf("release and ranking are not named: %+v", x)
			}
			// The verdict agrees with what Search returns for the same query.
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: tc.query, Limit: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			if got := contains(uris(res.Results), tc.target); got != (tc.want == retrieval.ExplainReturned) {
				t.Fatalf("search returned target=%v, explain says %s", got, x.Verdict)
			}
			switch tc.want {
			case retrieval.ExplainReturned:
				if x.Rank < 1 || res.Results[x.Rank-1].URI != tc.target {
					t.Fatalf("rank %d does not match search %v", x.Rank, uris(res.Results))
				}
			case retrieval.ExplainBelowLimit:
				if x.Rank <= tc.limit || len(x.Above) == 0 || len(x.Above) > 3 {
					t.Fatalf("below-limit trace: rank %d above %v", x.Rank, x.Above)
				}
			case retrieval.ExplainNotEligible:
				if len(x.Sections) == 0 {
					t.Fatal("no section trace for an ineligible target")
				}
				for _, s := range x.Sections {
					if s.Eligible || s.Reason == "" || s.Coverage >= x.MinCoverage && s.SectionMatched > 0 {
						t.Fatalf("section trace does not explain the drop: %+v (min %v)", s, x.MinCoverage)
					}
				}
			case retrieval.ExplainNotInPool, retrieval.ExplainNotVisible:
				if len(x.Sections) != 0 || x.Rank != 0 {
					t.Fatalf("a target outside the pool has a trace: %+v", x)
				}
			}
		})
	}
}

// A withdrawn item is not visible: Explain does not report it as merely
// unmatched, and it reads nothing the published reader could not.
func TestExplainTreatsAWithdrawnItemAsNotVisible(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := r.engine(retrieval.ModeSections)
	before, err := e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: "KAFKA_VALUE_FORMAT", Target: "kb://t/outbox"})
	if err != nil || before.Verdict != retrieval.ExplainReturned {
		t.Fatalf("before withdrawal: %+v %v", before, err)
	}
	r.withdraw("kb://t/outbox")
	after, err := e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: "KAFKA_VALUE_FORMAT", Target: "kb://t/outbox"})
	if err != nil || after.Verdict != retrieval.ExplainNotVisible {
		t.Fatalf("after withdrawal: %+v %v", after, err)
	}
}

// Explain leaves no row in the query log: it is not an agent read.
func TestExplainRecordsNoQuery(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	before := r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1`, r.ws)
	if _, err := r.engine(retrieval.ModeSections).Explain(t.Context(), src, retrieval.ExplainRequest{Query: "money.amount", Target: "kb://t/fields"}); err != nil {
		t.Fatal(err)
	}
	if after := r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1`, r.ws); after != before {
		t.Fatalf("explain logged %d queries", after-before)
	}
}

// In the lexical mode, Explain ranks the target among the whole-item results.
func TestExplainLexicalMode(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := r.engine(retrieval.ModeLexical)
	x, err := e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: "outbox retention", Target: "kb://t/outbox"})
	if err != nil || x.Verdict != retrieval.ExplainReturned || x.Rank != 1 || x.Mode != string(retrieval.ModeLexical) {
		t.Fatalf("lexical explain: %+v %v", x, err)
	}
	x, err = e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: "outbox retention", Target: "kb://t/limits"})
	if err != nil || x.Verdict != retrieval.ExplainNotInPool {
		t.Fatalf("lexical explain of an unmatched item: %+v %v", x, err)
	}
}

// In a fused ranking, Explain says whether the target reached the vector pool
// and, when it was cut, that VectorMinCosine cut it.
func TestExplainTracesTheVectorPool(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	f := newFake()
	e := vectorEngine(f, "workspace-shareable-v1", false)
	if _, _, err := e.EmbedPending(t.Context(), src, 100); err != nil {
		t.Fatal(err)
	}
	query := "ceiling for consumer transfers per day"
	x, err := e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: query, Target: "kb://t/limits"})
	if err != nil {
		t.Fatal(err)
	}
	if x.Verdict != retrieval.ExplainReturned || x.Vector == nil || !x.Vector.Ran || x.Vector.Rank != 1 || x.Vector.Cosine <= 0 {
		t.Fatalf("vector trace: %+v vector %+v", x, x.Vector)
	}
	e.Config.VectorMinCosine = 0.999
	x, err = e.Explain(t.Context(), src, retrieval.ExplainRequest{Query: query, Target: "kb://t/limits"})
	if err != nil {
		t.Fatal(err)
	}
	if x.Vector == nil || x.Vector.Rank != 0 || !x.Vector.BelowMinCosine || x.Verdict == retrieval.ExplainReturned {
		t.Fatalf("a target cut by the cosine floor: %+v vector %+v", x, x.Vector)
	}
	// Without an approved policy the vector path does not run, and the trace
	// says so instead of reporting an empty pool.
	off := vectorEngine(f, "", false)
	x, err = off.Explain(t.Context(), src, retrieval.ExplainRequest{Query: query, Target: "kb://t/limits"})
	if err != nil || x.Vector == nil || x.Vector.Ran || len(x.Warnings) == 0 {
		t.Fatalf("unavailable vector path: %+v %v", x, err)
	}
}

func TestExplainRejectsABadRequest(t *testing.T) {
	e := retrieval.Engine{Config: retrieval.DefaultConfig()}
	for _, req := range []retrieval.ExplainRequest{{Query: "", Target: "kb://t/a"}, {Query: "a", Target: " "}} {
		if _, err := e.Explain(t.Context(), nil, req); !errors.Is(err, retrieval.ErrInvalid) && err == nil {
			t.Fatalf("%+v accepted", req)
		}
	}
}
