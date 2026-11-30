package retrieval_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// 34-F: the existing banking retrieval evaluation (examples/banking/tests/cases.json)
// still passes under every ranking mode. No case that the full-text baseline
// answers is lost by section ranking or by the hashed-token reranker, and no
// mode adds a critical regression.
func Test34FExistingRetrievalEvaluationIsNotRegressed(t *testing.T) {
	cases, err := evaluations.Load(filepath.Join(repoRoot(t), "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	r.installDir(filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge"))
	ctx := context.Background()
	run := func(mode retrieval.Mode) evaluations.Report {
		t.Helper()
		cfg := retrieval.DefaultConfig()
		cfg.Mode = mode
		svc := r.reader(cfg)
		e := retrieval.Engine{Config: cfg}
		src := retrieval.PublishedSource(svc, r.ws)
		report, err := evaluations.RunRetrieval(ctx, cases, func(ctx context.Context, q string) ([]evaluations.Hit, error) {
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: q, Limit: 3})
			if err != nil {
				return nil, err
			}
			var out []evaluations.Hit
			for _, h := range res.Results {
				item, err := svc.Get(ctx, r.ws, h.URI, "")
				if err != nil {
					return nil, err
				}
				out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
			}
			return out, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	baseline := run(retrieval.ModeLexical)
	if baseline.Passed+baseline.Failed != 11 {
		t.Fatalf("the evaluation has %d documentation-gap cases, want 11", baseline.Passed+baseline.Failed)
	}
	t.Logf("lexical baseline: passed=%d failed=%d critical_regressions=%d", baseline.Passed, baseline.Failed, baseline.CriticalRegressions)
	for _, mode := range []retrieval.Mode{retrieval.ModeHashedToken, retrieval.ModeSections} {
		got := run(mode)
		t.Logf("%s: passed=%d failed=%d critical_regressions=%d", mode, got.Passed, got.Failed, got.CriticalRegressions)
		if got.Passed < baseline.Passed || got.CriticalRegressions > baseline.CriticalRegressions {
			t.Fatalf("%s regresses the existing evaluation: %+v vs %+v", mode, got, baseline)
		}
		passed := map[string]bool{}
		for _, res := range got.Results {
			passed[res.ID] = res.Passed
		}
		for _, res := range baseline.Results {
			if res.Passed && !passed[res.ID] {
				t.Fatalf("%s lost case %s that the baseline answers", mode, res.ID)
			}
		}
	}
}
