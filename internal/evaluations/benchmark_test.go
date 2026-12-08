package evaluations

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
)

func closeTo(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func benchmarkOf(cases ...BenchmarkCase) Benchmark {
	b := Benchmark{Version: 1, Name: "unit", K: 5}
	b.Cases = cases
	return b
}

// filler pads a dataset to the minimum size with answerable cases of every kind.
func filler(n int) []BenchmarkCase {
	kinds := []string{KindIdentifier, KindParaphrase, KindAmbiguous, KindStale, KindMultiDomain, KindNoAnswer}
	var out []BenchmarkCase
	for i := range n {
		kind := kinds[i%len(kinds)]
		split := SplitDev
		if i%2 == 0 {
			split = SplitHeldOut
		}
		c := BenchmarkCase{ID: fmt.Sprintf("pad-%d", i), Split: split, Kind: kind, Query: "q"}
		if kind == KindNoAnswer {
			c.NoAnswer = true
		} else {
			c.Relevant = []string{"pad"}
		}
		out = append(out, c)
	}
	return out
}

// 34-D: the metrics are computed exactly and every denominator is reported. The
// expected values are worked out by hand in the comments.
func Test34DMetricsAreExactWithDenominators(t *testing.T) {
	cases := []BenchmarkCase{
		// relevant a,b ; results x,a,y,b,z -> hits 2 of 2, first rank 2.
		// precision 2/5, recall 1, RR 1/2, nDCG = (1/log2(3)+1/log2(5)) / (1+1/log2(3)).
		{ID: "q1", Split: SplitHeldOut, Kind: KindIdentifier, Critical: true, Query: "q1", Relevant: []string{"a", "b"}, ExpectText: "needle"},
		// relevant c ; results d,e -> no hit. precision 0, recall 0, RR 0.
		{ID: "q2", Split: SplitDev, Kind: KindParaphrase, Query: "q2", Relevant: []string{"c"}, Forbidden: []string{"f"}},
		// no-answer ; returns f (forbidden) -> a false positive and an exposure.
		{ID: "q3", Split: SplitHeldOut, Kind: KindNoAnswer, Query: "q3", NoAnswer: true, Forbidden: []string{"f"}},
		// no-answer ; returns nothing -> correct.
		{ID: "q4", Split: SplitDev, Kind: KindNoAnswer, Query: "q4", NoAnswer: true},
	}
	b := benchmarkOf(append(cases, filler(40)...)...)
	answers := map[string]Observation{
		"q1": {URIs: []string{"x", "a", "y", "b", "z", "a"}, Texts: []string{"", "has needle", "", "", "", ""}},
		"q2": {URIs: []string{"d", "e"}},
		"q3": {URIs: []string{"f"}},
		"q4": {},
	}
	rep, err := RunBenchmark(t.Context(), b, "unit", func(_ context.Context, c BenchmarkCase) (Observation, error) {
		if o, ok := answers[c.ID]; ok {
			return o, nil
		}
		return Observation{URIs: []string{"pad"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	q := rep.Queries[0]
	if q.Hits != 2 || q.Relevant != 2 || q.Considered != 5 || q.FirstRank != 2 || !closeTo(q.Precision, 0.4) || !closeTo(q.Recall, 1) || !closeTo(q.RR, 0.5) {
		t.Fatalf("q1: %+v", q)
	}
	wantNDCG := (1/math.Log2(3) + 1/math.Log2(5)) / (1 + 1/math.Log2(3))
	if !closeTo(q.NDCG, wantNDCG) {
		t.Fatalf("nDCG %v want %v", q.NDCG, wantNDCG)
	}
	if q.Supported == nil || !*q.Supported {
		t.Fatalf("answer support: %+v", q.Supported)
	}
	if q2 := rep.Queries[1]; q2.Hits != 0 || q2.Precision != 0 || q2.RR != 0 || q2.NDCG != 0 || q2.FirstRank != 0 {
		t.Fatalf("q2: %+v", q2)
	}
	if q3 := rep.Queries[2]; len(q3.ForbiddenReturned) != 1 || q3.ForbiddenReturned[0] != "f" {
		t.Fatalf("q3: %+v", q3)
	}
	all := rep.All
	// 44 cases: 4 labelled above plus 40 padding. The padding is 6 no-answer
	// cases (i%6==5 for i<40) and 34 answerable ones that each find their one
	// relevant page at rank 1.
	if all.NoAnswer != 2+6 || all.Answerable != 2+34 {
		t.Fatalf("denominators: %+v", all)
	}
	if all.NoAnswerFalsePositives != 1+6 { // q3 and the padding no-answer cases that return "pad"
		t.Fatalf("false positives %d", all.NoAnswerFalsePositives)
	}
	if all.ForbiddenExposures != 1 || all.SupportCases != 1 || all.SupportedCases != 1 {
		t.Fatalf("exposures %d support %d/%d", all.ForbiddenExposures, all.SupportedCases, all.SupportCases)
	}
	wantRecall := (1.0 + 0.0 + 34) / 36
	if !closeTo(all.Recall, wantRecall) {
		t.Fatalf("recall %v want %v", all.Recall, wantRecall)
	}
	if !closeTo(all.CriticalRecall, 1) || all.CriticalAnswerable != 1 {
		t.Fatalf("critical: %+v", all)
	}
	if rep.Cases != 44 || rep.K != 5 || rep.Mode != "unit" {
		t.Fatalf("report header: %+v", rep)
	}
}

func TestPercentileIsNearestRank(t *testing.T) {
	data := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for p, want := range map[int]int64{50: 5, 95: 10, 10: 1, 100: 10} {
		if got := Percentile(data, p); got != want {
			t.Fatalf("p%d = %d, want %d", p, got, want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Fatal("empty percentile")
	}
}

// 34-D: the release rule. Held-out critical recall and MRR must not drop, nothing
// forbidden may be returned and no-answer false positives must not grow.
func Test34DCompareBenchmarkRule(t *testing.T) {
	base := BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.8}, All: Aggregate{NoAnswerFalsePositives: 1}}
	for name, tc := range map[string]struct {
		candidate BenchmarkReport
		want      []string
	}{
		"equal":           {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.8}, All: Aggregate{NoAnswerFalsePositives: 1}}, nil},
		"better":          {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.9}}, nil},
		"recall drops":    {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 0.5, MRR: 0.8}, All: Aggregate{NoAnswerFalsePositives: 1}}, []string{"heldout_critical_recall_at_k"}},
		"mrr drops":       {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.7}, All: Aggregate{NoAnswerFalsePositives: 1}}, []string{"heldout_mrr"}},
		"forbidden":       {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.8}, All: Aggregate{ForbiddenExposures: 1, NoAnswerFalsePositives: 1}}, []string{"forbidden_exposures"}},
		"false positives": {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 1, MRR: 0.8}, All: Aggregate{NoAnswerFalsePositives: 2}}, []string{"no_answer_false_positives"}},
		"all of them":     {BenchmarkReport{Heldout: Aggregate{CriticalRecall: 0, MRR: 0}, All: Aggregate{ForbiddenExposures: 2, NoAnswerFalsePositives: 5}}, []string{"heldout_critical_recall_at_k", "heldout_mrr", "forbidden_exposures", "no_answer_false_positives"}},
	} {
		var got []string
		for _, r := range CompareBenchmark(base, tc.candidate) {
			got = append(got, r.Metric)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Fatalf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// 34-D: a dataset that cannot support the measurement is refused.
func Test34DBenchmarkValidation(t *testing.T) {
	good := benchmarkOf(filler(40)...)
	if err := good.Validate(); err != nil {
		t.Fatalf("the filler dataset is invalid: %v", err)
	}
	mutations := map[string]func(*Benchmark){
		"too few cases":       func(b *Benchmark) { b.Cases = b.Cases[:10] },
		"duplicate id":        func(b *Benchmark) { b.Cases[1].ID = b.Cases[0].ID },
		"no split":            func(b *Benchmark) { b.Cases[0].Split = "" },
		"unknown kind":        func(b *Benchmark) { b.Cases[0].Kind = "vibes" },
		"no-answer relevant":  func(b *Benchmark) { b.Cases[5].Relevant = []string{"x"} },
		"answerable no label": func(b *Benchmark) { b.Cases[0].Relevant = nil },
		"relevant forbidden":  func(b *Benchmark) { b.Cases[0].Forbidden = []string{"pad"} },
		"bad k":               func(b *Benchmark) { b.K = 0 },
		"empty query":         func(b *Benchmark) { b.Cases[0].Query = " " },
	}
	for name, mutate := range mutations {
		b := benchmarkOf(filler(40)...)
		b.Cases = append([]BenchmarkCase(nil), b.Cases...)
		for i := range b.Cases {
			b.Cases[i].Relevant = append([]string(nil), b.Cases[i].Relevant...)
		}
		mutate(&b)
		if err := b.Validate(); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

// ADR 0024: a relational case is accepted and not required, and the bundle
// precision proxy is the share of bundle sections labelled relevant, averaged
// over answerable cases that returned a bundle.
func TestRelationalKindAndBundlePrecision(t *testing.T) {
	if err := benchmarkOf(filler(40)...).Validate(); err != nil {
		t.Fatalf("a dataset without relational cases is invalid: %v", err)
	}
	cases := []BenchmarkCase{
		// bundle a,a,x,b -> 3 of 4 sections relevant.
		{ID: "r1", Split: SplitHeldOut, Kind: KindRelational, Query: "r1", Relevant: []string{"a", "b"}},
		// bundle y -> 0 of 1.
		{ID: "r2", Split: SplitHeldOut, Kind: KindRelational, Query: "r2", Relevant: []string{"c"}},
		// empty bundle -> not counted.
		{ID: "r3", Split: SplitDev, Kind: KindRelational, Query: "r3", Relevant: []string{"c"}},
		// a no-answer bundle is never in the proxy.
		{ID: "r4", Split: SplitHeldOut, Kind: KindNoAnswer, Query: "r4", NoAnswer: true},
	}
	b := benchmarkOf(append(cases, filler(40)...)...)
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	answers := map[string]Observation{
		"r1": {URIs: []string{"a", "x", "b"}, Bundle: []string{"a", "a", "x", "b"}},
		"r2": {URIs: []string{"y"}, Bundle: []string{"y"}},
		"r4": {URIs: []string{"z"}, Bundle: []string{"z"}},
	}
	rep, err := RunBenchmark(t.Context(), b, "context", func(_ context.Context, c BenchmarkCase) (Observation, error) {
		return answers[c.ID], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	q := rep.Queries[0]
	if q.BundleSections != 4 || q.BundleRelevant != 3 || !closeTo(q.BundlePrecision, 0.75) {
		t.Fatalf("r1 %+v", q)
	}
	if rep.Heldout.BundleCases != 2 || !closeTo(rep.Heldout.BundlePrecision, 0.375) {
		t.Fatalf("held-out proxy %d %v", rep.Heldout.BundleCases, rep.Heldout.BundlePrecision)
	}
	if rep.Dev.BundleCases != 0 || rep.Dev.BundlePrecision != 0 {
		t.Fatalf("dev proxy %+v", rep.Dev)
	}
}
