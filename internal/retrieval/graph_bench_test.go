package retrieval_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// contextRetriever adapts knowledge.context to the benchmark harness. The
// ranked URIs are the bundle's items in bundle order with repeats removed,
// and Bundle keeps one URI per section, so the precision proxy counts every
// section the agent would read.
func contextRetriever(e retrieval.Engine, src retrieval.Source) evaluations.Retriever {
	return func(ctx context.Context, c evaluations.BenchmarkCase) (evaluations.Observation, error) {
		var types []string
		if c.Type != "" {
			types = []string{c.Type}
		}
		bundle, err := e.Context(ctx, src, retrieval.ContextRequest{Query: c.Query, Types: types, Domain: c.Domain})
		if err != nil {
			return evaluations.Observation{}, err
		}
		var obs evaluations.Observation
		seen := map[string]bool{}
		for _, it := range bundle.Items {
			obs.Bundle = append(obs.Bundle, it.URI)
			if !seen[it.URI] {
				seen[it.URI] = true
				obs.URIs = append(obs.URIs, it.URI)
				obs.Sections = append(obs.Sections, it.SectionID)
			}
		}
		return obs, nil
	}
}

// runContext scores knowledge.context over the benchmark with one graph
// configuration. The zero GraphConfig is expansion off.
func runContext(r *rig, b evaluations.Benchmark, name string, g retrieval.GraphConfig) (evaluations.BenchmarkReport, error) {
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.Graph = g
	if err := cfg.Validate(); err != nil {
		return evaluations.BenchmarkReport{}, err
	}
	svc := r.reader(cfg)
	return evaluations.RunBenchmark(r.t.Context(), b, name, contextRetriever(retrieval.Engine{Config: cfg}, retrieval.PublishedSource(svc, r.ws)))
}

// graphCandidate is the expansion setting compared with expansion off. It was
// chosen on the dev split only, after the held-out relational cases were
// committed: every weight from 0.25 to 2 gave the same dev result, because a
// neighbour only fills budget the matches left, and MaxRelated 2 kept the
// highest dev recall with the least loss of bundle precision.
var graphCandidate = retrieval.GraphConfig{Weight: 1, Depth: 1, MaxRelated: 2}

// contextReports runs knowledge.context with expansion off and with the
// candidate setting and logs the ADR 0024 adoption comparison. Forbidden
// exposure and no-answer false positives must not rise; the rest is
// reported, and the outcome is recorded in the ADR, not decided here.
func contextReports(t *testing.T, r *rig, b evaluations.Benchmark) map[string]evaluations.BenchmarkReport {
	t.Helper()
	out := map[string]evaluations.BenchmarkReport{}
	for name, g := range map[string]retrieval.GraphConfig{"context-off": {}, "context-graph": graphCandidate} {
		rep, err := runContext(r, b, name, g)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = rep
	}
	off, on := out["context-off"], out["context-graph"]
	t.Logf("%-13s %-8s %5s %5s %5s %5s %5s %5s %4s %7s %7s", "context", "split", "ans", "R@5", "MRR", "critR", "bprec", "FP", "forb", "p50us", "p95us")
	for _, name := range []string{"context-off", "context-graph"} {
		rep := out[name]
		for _, split := range []struct {
			name string
			a    evaluations.Aggregate
		}{{"all", rep.All}, {"heldout", rep.Heldout}, {"dev", rep.Dev}} {
			a := split.a
			t.Logf("%-13s %-8s %2d+%-2d %5.3f %5.3f %5.3f %5.3f %2d/%-2d %4d %7d %7d", name, split.name, a.Answerable, a.NoAnswer, a.Recall, a.MRR,
				a.CriticalRecall, a.BundlePrecision, a.NoAnswerFalsePositives, a.NoAnswer, a.ForbiddenExposures, a.LatencyP50us, a.LatencyP95us)
		}
	}
	for i, q := range on.Queries {
		if q.Kind == evaluations.KindRelational {
			t.Logf("relational %-26s %-7s off hits=%d/%d bprec=%.2f  on hits=%d/%d bprec=%.2f", q.ID, q.Split,
				off.Queries[i].Hits, q.Relevant, off.Queries[i].BundlePrecision, q.Hits, q.Relevant, q.BundlePrecision)
		}
	}
	regs := evaluations.CompareBenchmark(off, on)
	gain := len(regs) == 0 && (on.Heldout.CriticalRecall > off.Heldout.CriticalRecall+evaluations.Epsilon || on.Heldout.MRR > off.Heldout.MRR+evaluations.Epsilon)
	precisionHeld := on.Heldout.BundlePrecision >= off.Heldout.BundlePrecision-evaluations.Epsilon
	t.Logf("ADR 0024 adoption: held-out gain=%v precision proxy held=%v (%.3f -> %.3f) regressions=%+v", gain, precisionHeld,
		off.Heldout.BundlePrecision, on.Heldout.BundlePrecision, regs)
	if on.All.ForbiddenExposures != 0 || on.All.NoAnswerFalsePositives > off.All.NoAnswerFalsePositives {
		t.Fatalf("graph expansion exposed a forbidden item or answered a no-answer case: %+v", on.All)
	}
	if retrieval.DefaultConfig().Graph.Weight != 0 {
		t.Fatal("a benchmark result must not turn expansion on by default")
	}
	return out
}
