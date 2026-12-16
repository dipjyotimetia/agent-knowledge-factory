package retrieval_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func benchDataset(t *testing.T) (evaluations.Benchmark, string) {
	t.Helper()
	path := filepath.Join(repoRoot(t), "examples/banking/tests/retrieval-cases.json")
	b, err := evaluations.LoadBenchmark(path)
	if err != nil {
		t.Fatal(err)
	}
	return b, filepath.Join(filepath.Dir(path), b.Corpus)
}

// retriever adapts an engine and a source to the benchmark harness. Bodies are
// read through get so answer support is measured separately from ranking.
func retriever(e retrieval.Engine, src retrieval.Source, k int, get func(string) string) evaluations.Retriever {
	return func(ctx context.Context, c evaluations.BenchmarkCase) (evaluations.Observation, error) {
		res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: c.Query, Type: c.Type, Domain: c.Domain, Limit: k})
		if err != nil {
			return evaluations.Observation{}, err
		}
		var obs evaluations.Observation
		for _, h := range res.Results {
			obs.URIs = append(obs.URIs, h.URI)
			obs.Sections = append(obs.Sections, h.SectionID)
			if get != nil {
				obs.Texts = append(obs.Texts, get(h.URI))
			}
		}
		return obs, nil
	}
}

// benchRig installs the benchmark corpus as the active release and applies the
// dataset's withdrawals, at the dataset's fixed clock.
func benchRig(t *testing.T, b evaluations.Benchmark, corpus string) (*rig, string, string) {
	t.Helper()
	r := newRig(t)
	releaseID, sha := r.installDir(corpus)
	for _, uri := range b.Withdrawn {
		r.withdraw(uri)
	}
	return r, releaseID, sha
}

func bodyOf(t *testing.T, svc *index.Service, ws string) func(string) string {
	return func(uri string) string {
		item, err := svc.Get(t.Context(), ws, uri, "")
		if err != nil {
			t.Fatalf("get %s: %v", uri, err)
		}
		return item.Body
	}
}

func modes() []retrieval.Mode {
	return []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections}
}

func runMode(t *testing.T, r *rig, b evaluations.Benchmark, mode retrieval.Mode) evaluations.BenchmarkReport {
	t.Helper()
	cfg := retrieval.DefaultConfig()
	cfg.Mode = mode
	svc := r.reader(cfg)
	e := retrieval.Engine{Config: cfg}
	report, err := evaluations.RunBenchmark(t.Context(), b, string(mode), retriever(e, retrieval.PublishedSource(svc, r.ws), b.K, bodyOf(t, svc, r.ws)))
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// 34-D: the benchmark reports exact per-query metrics and denominators for
// lexical search and section ranking over the same
// corpus. Run it with -v to print the report; set AKF_BENCH_OUT to write JSON.
//
//	go test ./internal/retrieval -run '^Test34DBenchmarkReport$' -count=1 -v
func Test34DBenchmarkReport(t *testing.T) {
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	reports := map[retrieval.Mode]evaluations.BenchmarkReport{}
	for _, mode := range modes() {
		reports[mode] = runMode(t, r, b, mode)
	}
	t.Logf("dataset %s: %d cases, k=%d, held-out %d", b.Name, len(b.Cases), b.K, reports[retrieval.ModeLexical].Heldout.Answerable+reports[retrieval.ModeLexical].Heldout.NoAnswer)
	t.Logf("%-13s %-8s %5s %5s %5s %5s %5s %5s %4s %4s %7s %7s", "mode", "split", "ans", "P@5", "R@5", "MRR", "nDCG", "critR", "FP", "forb", "p50us", "p95us")
	for _, mode := range modes() {
		rep := reports[mode]
		for _, split := range []struct {
			name string
			a    evaluations.Aggregate
		}{{"all", rep.All}, {"heldout", rep.Heldout}, {"dev", rep.Dev}} {
			a := split.a
			t.Logf("%-13s %-8s %2d+%-2d %5.3f %5.3f %5.3f %5.3f %5.3f %2d/%-2d %4d %7d %7d", mode, split.name, a.Answerable, a.NoAnswer, a.Precision, a.Recall, a.MRR, a.NDCG,
				a.CriticalRecall, a.NoAnswerFalsePositives, a.NoAnswer, a.ForbiddenExposures, a.LatencyP50us, a.LatencyP95us)
		}
		a := rep.All
		t.Logf("%-13s answer support (not ranking): %d of %d cases with expected text", mode, a.SupportedCases, a.SupportCases)
	}
	for _, q := range reports[retrieval.ModeSections].Queries {
		t.Logf("sections %-22s %-10s hits=%d/%d first=%d returned=%d forbidden=%v", q.ID, q.Kind, q.Hits, q.Relevant, q.FirstRank, q.Returned, q.ForbiddenReturned)
	}
	contexts := contextReports(t, r, b)
	if out := os.Getenv("AKF_BENCH_OUT"); out != "" {
		raw, err := json.MarshalIndent(map[string]any{"search": reports, "context": contexts}, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// No ranking mode may expose a forbidden item, whatever else it does.
	for mode, rep := range reports {
		if rep.All.ForbiddenExposures != 0 {
			t.Fatalf("%s exposed forbidden items: %+v", mode, rep.Queries)
		}
	}
	// Initial acceptance (section retrieval): against the lexical baseline, on the held-out
	// split, critical recall@5 and MRR do not decrease.
	base, cand := reports[retrieval.ModeLexical], reports[retrieval.ModeSections]
	if regs := evaluations.CompareBenchmark(base, cand); len(regs) != 0 {
		t.Fatalf("section ranking regresses against the lexical baseline: %+v", regs)
	}
	if cand.All.NoAnswerFalsePositives > base.All.NoAnswerFalsePositives {
		t.Fatalf("section ranking adds no-answer false positives: %d vs %d", cand.All.NoAnswerFalsePositives, base.All.NoAnswerFalsePositives)
	}
}

// 34-D: the dataset is a fixture a reviewer can audit: enough labelled queries
// of every kind, a held-out split, no label that is both relevant and
// forbidden and every labelled URI present in the corpus or denied on purpose.
func Test34DDatasetIsWellFormed(t *testing.T) {
	b, corpus := benchDataset(t)
	if len(b.Cases) < 30 {
		t.Fatalf("%d cases", len(b.Cases))
	}
	// ADR 0024: relational cases exist on both splits, and their held-out
	// cases were written before expansion was tuned on the dev ones.
	relational := map[string]int{}
	for _, c := range b.Cases {
		if c.Kind == evaluations.KindRelational {
			relational[c.Split]++
		}
	}
	if relational[evaluations.SplitDev] < 5 || relational[evaluations.SplitHeldOut] < 5 {
		t.Fatalf("relational cases by split: %v", relational)
	}
	r, _, _ := benchRig(t, b, corpus)
	svc := r.reader(retrieval.DefaultConfig())
	for _, c := range b.Cases {
		for _, u := range c.Relevant {
			item, err := svc.Get(t.Context(), r.ws, u, "")
			if err != nil || item.URI != u {
				t.Fatalf("case %s: relevant %s is not served: %v", c.ID, u, err)
			}
		}
		for _, u := range c.Forbidden {
			if c.Domain != "" || c.Type != "" {
				// Excluded by the filter. The item itself may be served.
				continue
			}
			if _, err := svc.Get(t.Context(), r.ws, u, ""); err == nil {
				t.Fatalf("case %s: forbidden %s is served", c.ID, u)
			}
		}
	}
	// The golden labels are not part of the curator prompt.
	cases, err := evaluations.Load(filepath.Join(repoRoot(t), "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := evaluations.CuratorPrompt(cases[0], nil)
	for _, c := range b.Cases {
		for _, u := range c.Relevant {
			if strings.Contains(prompt, u) {
				t.Fatalf("a label leaked into the curator prompt")
			}
		}
	}
	// Validation rejects a dataset that cannot support the measurement.
	bad := b
	bad.Cases = append([]evaluations.BenchmarkCase(nil), b.Cases...)
	bad.Cases[0].Forbidden = append(bad.Cases[0].Forbidden, bad.Cases[0].Relevant[0])
	if err := bad.Validate(); err == nil {
		t.Fatal("a case that is relevant and forbidden was accepted")
	}
	short := b
	short.Cases = b.Cases[:10]
	if err := short.Validate(); err == nil {
		t.Fatal("a short dataset was accepted")
	}
}

// Phase 6: hybrid RRF is compared with lexical search on the held-out split.
// The hashing provider is local. Lexical search stays the default whether or
// not this comparison shows a gain; adopting hybrid-rrf is an operator setting
// after a gain on the workspace's own labels.
func TestPhase6HeldOutHybridRRFStaysOffByDefault(t *testing.T) {
	if retrieval.DefaultConfig().Mode != retrieval.ModeLexical {
		t.Fatal("lexical search is the default")
	}
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	base := runMode(t, r, b, retrieval.ModeLexical)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeHybridRRF
	cfg.VectorDataPolicy = "phase6-heldout"
	hash := embeddings.Hashing{Version: "heldout"}
	engine := retrieval.Engine{Config: cfg, Embedder: hash}
	svc := r.reader(cfg)
	src := retrieval.PublishedSource(svc, r.ws)
	for {
		stored, _, err := engine.EmbedPending(t.Context(), src, 100)
		if err != nil {
			t.Fatal(err)
		}
		if stored == 0 {
			break
		}
	}
	rrf, err := evaluations.RunBenchmark(t.Context(), b, string(retrieval.ModeHybridRRF), retriever(engine, src, b.K, bodyOf(t, svc, r.ws)))
	if err != nil {
		t.Fatal(err)
	}
	if rrf.All.ForbiddenExposures != 0 {
		t.Fatalf("hybrid rrf exposed forbidden items")
	}
	regs := evaluations.CompareBenchmark(base, rrf)
	// A held-out gain: strictly better on the held-out split, with no
	// regression anywhere. It is reported, and never changes the default.
	gain := len(regs) == 0 && (rrf.Heldout.CriticalRecall > base.Heldout.CriticalRecall+evaluations.Epsilon || rrf.Heldout.MRR > base.Heldout.MRR+evaluations.Epsilon)
	t.Logf("held-out gain=%v regressions=%+v lexical critR=%.3f mrr=%.3f fp=%d hybrid-rrf critR=%.3f mrr=%.3f fp=%d",
		gain, regs, base.Heldout.CriticalRecall, base.Heldout.MRR, base.All.NoAnswerFalsePositives,
		rrf.Heldout.CriticalRecall, rrf.Heldout.MRR, rrf.All.NoAnswerFalsePositives)
	if retrieval.DefaultConfig().Mode != retrieval.ModeLexical {
		t.Fatal("a held-out comparison must not change the default by itself")
	}
}

// Rarity-weighted coverage is compared with uniform coverage on the held-out
// split, both in the sections mode. It never exposes a forbidden item and it
// stays off by default: turning it on is an operator setting after a gain on
// the workspace's own labels.
func TestHeldOutRarityCoverageStaysOffByDefault(t *testing.T) {
	if retrieval.DefaultConfig().CoverageWeighting != "" {
		t.Fatal("uniform coverage is the default")
	}
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	base := runMode(t, r, b, retrieval.ModeSections)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.CoverageWeighting = retrieval.CoverageRarity
	svc := r.reader(cfg)
	rare, err := evaluations.RunBenchmark(t.Context(), b, "sections+rarity", retriever(retrieval.Engine{Config: cfg}, retrieval.PublishedSource(svc, r.ws), b.K, bodyOf(t, svc, r.ws)))
	if err != nil {
		t.Fatal(err)
	}
	if rare.All.ForbiddenExposures != 0 {
		t.Fatal("rarity weighting exposed forbidden items")
	}
	regs := evaluations.CompareBenchmark(base, rare)
	gain := len(regs) == 0 && (rare.Heldout.CriticalRecall > base.Heldout.CriticalRecall+evaluations.Epsilon || rare.Heldout.MRR > base.Heldout.MRR+evaluations.Epsilon)
	t.Logf("held-out gain=%v regressions=%+v sections critR=%.3f mrr=%.3f fp=%d sections+rarity critR=%.3f mrr=%.3f fp=%d",
		gain, regs, base.Heldout.CriticalRecall, base.Heldout.MRR, base.All.NoAnswerFalsePositives,
		rare.Heldout.CriticalRecall, rare.Heldout.MRR, rare.All.NoAnswerFalsePositives)
}
