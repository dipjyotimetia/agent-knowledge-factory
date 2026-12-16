package evaluations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

// Benchmark is a labelled retrieval dataset (section retrieval). It measures ranking: which
// URIs come back, in what order, and what must never come back. It does not
// measure whether an agent answers correctly. Labels and expected text live
// only here. They are never passed to the curator or a model.
type Benchmark struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
	// Corpus is a directory, relative to the dataset file, holding the OKF
	// tree the labels refer to.
	Corpus string `json:"corpus"`
	// Clock is the fixed time the corpus is indexed and read at, so lifecycle
	// outcomes do not depend on the day the benchmark runs.
	Clock string `json:"clock"`
	// K is the cut-off of the ranking metrics.
	K int `json:"k"`
	// Withdrawn lists URIs an operator withdrawal is recorded for before the
	// run. They are served by the corpus and must not be returned.
	Withdrawn []string        `json:"withdrawn"`
	Cases     []BenchmarkCase `json:"cases"`
}

// BenchmarkCase is one labelled query.
type BenchmarkCase struct {
	ID    string `json:"id"`
	Split string `json:"split"`
	Kind  string `json:"kind"`
	// Critical cases gate release: a regression on one blocks.
	Critical bool   `json:"critical"`
	Query    string `json:"query"`
	Type     string `json:"type,omitempty"`
	Domain   string `json:"domain,omitempty"`
	// Relevant are the URIs a correct result set contains.
	Relevant []string `json:"relevant"`
	// Forbidden are URIs that must never be returned for this query: deprecated,
	// draft, stale-critical or withdrawn items.
	Forbidden []string `json:"forbidden"`
	// NoAnswer marks a query the knowledge cannot answer. The correct result
	// is nothing.
	NoAnswer bool `json:"no_answer"`
	// ExpectText, when set, is text the top results' bodies should contain. It
	// is reported separately from ranking.
	ExpectText string `json:"expect_text,omitempty"`
}

// Dataset splits. Development cases may be inspected while tuning. Held-out
// cases are only read to report and to gate.
const (
	SplitDev     = "dev"
	SplitHeldOut = "heldout"
)

// Case kinds.
const (
	KindIdentifier  = "identifier"
	KindParaphrase  = "paraphrase"
	KindAmbiguous   = "ambiguous"
	KindNoAnswer    = "no-answer"
	KindStale       = "stale"
	KindMultiDomain = "multi-domain"
	// KindRelational is a case whose correct page shares few words with the
	// query and is reachable by a knowledge edge from a page that matches it
	// (ADR 0024). It is optional, so a workspace dataset written before graph
	// expansion stays valid.
	KindRelational = "relational"
	// KindObserved is a case harvested from the workspace's own query log:
	// a query an agent asked and the item it then reported using
	// (internal/evaluations/harvest). It is optional.
	KindObserved = "observed"
)

// benchmarkKinds are the kinds every dataset must contain.
var benchmarkKinds = map[string]bool{KindIdentifier: true, KindParaphrase: true, KindAmbiguous: true, KindNoAnswer: true, KindStale: true, KindMultiDomain: true}

// optionalKinds are accepted and not required.
var optionalKinds = map[string]bool{KindRelational: true, KindObserved: true}

// LoadBenchmark reads and validates a dataset.
func LoadBenchmark(path string) (Benchmark, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is the operator dataset file, not request input
	if err != nil {
		return Benchmark{}, err
	}
	var b Benchmark
	if err := json.Unmarshal(raw, &b); err != nil {
		return Benchmark{}, fmt.Errorf("decode benchmark: %w", err)
	}
	return b, b.Validate()
}

// Validate refuses a dataset that could not support an honest measurement.
func (b Benchmark) Validate() error {
	if b.Version != 1 || b.Name == "" || b.K < 1 || b.K > 20 {
		return errors.New("benchmark: version, name and k are required")
	}
	if len(b.Cases) < 30 {
		return fmt.Errorf("benchmark has %d cases, want at least 30", len(b.Cases))
	}
	ids := map[string]bool{}
	kinds := map[string]int{}
	heldout := 0
	for _, c := range b.Cases {
		switch {
		case c.ID == "" || ids[c.ID]:
			return fmt.Errorf("benchmark: duplicate or empty case id %q", c.ID)
		case strings.TrimSpace(c.Query) == "":
			return fmt.Errorf("benchmark case %s: empty query", c.ID)
		case c.Split != SplitDev && c.Split != SplitHeldOut:
			return fmt.Errorf("benchmark case %s: split must be dev or heldout", c.ID)
		case !benchmarkKinds[c.Kind] && !optionalKinds[c.Kind]:
			return fmt.Errorf("benchmark case %s: unknown kind %q", c.ID, c.Kind)
		case c.NoAnswer && len(c.Relevant) > 0:
			return fmt.Errorf("benchmark case %s: a no-answer case has no relevant URIs", c.ID)
		case !c.NoAnswer && len(c.Relevant) == 0:
			return fmt.Errorf("benchmark case %s: an answerable case needs relevant URIs", c.ID)
		}
		forbidden := map[string]bool{}
		for _, u := range c.Forbidden {
			forbidden[u] = true
		}
		for _, u := range c.Relevant {
			if forbidden[u] {
				return fmt.Errorf("benchmark case %s: %s is both relevant and forbidden", c.ID, u)
			}
		}
		ids[c.ID] = true
		kinds[c.Kind]++
		if c.Split == SplitHeldOut {
			heldout++
		}
	}
	for kind := range benchmarkKinds {
		if kinds[kind] == 0 {
			return fmt.Errorf("benchmark has no %s case", kind)
		}
	}
	if heldout < 10 {
		return fmt.Errorf("benchmark has %d held-out cases, want at least 10", heldout)
	}
	return nil
}

// Observation is what a retriever returned for one query: result URIs in rank
// order and, optionally, the text that supports them.
type Observation struct {
	URIs []string
	// Texts are the bodies of the same results, in the same order, when the
	// runner fetched them. Empty means answer support was not measured.
	Texts []string
	// Sections are the cited section IDs, in order. They are reported so a
	// reorder of an item is visible, and are not scored.
	Sections []string
	// Bundle is the URI of every section of a context bundle, in bundle
	// order, repeats included. When set, the bundle precision proxy is the
	// share of these sections whose URI is labelled relevant (ADR 0024).
	Bundle []string
}

// Retriever answers one benchmark case.
type Retriever func(ctx context.Context, c BenchmarkCase) (Observation, error)

// QueryMetrics are the exact numbers of one query. Nothing is rounded.
type QueryMetrics struct {
	ID       string   `json:"id"`
	Split    string   `json:"split"`
	Kind     string   `json:"kind"`
	Critical bool     `json:"critical"`
	NoAnswer bool     `json:"no_answer"`
	Returned int      `json:"returned"`
	Results  []string `json:"results"`
	Sections []string `json:"sections,omitempty"`
	// Hits is the number of relevant URIs in the top K. Relevant is the number
	// of labelled URIs. Precision is Hits/Considered, where Considered is the
	// number of results within the top K, and is zero when nothing returned.
	Hits       int `json:"hits"`
	Relevant   int `json:"relevant"`
	Considered int `json:"considered"`
	// FirstRank is the 1-based rank of the first relevant result, 0 for none.
	FirstRank int     `json:"first_rank"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	RR        float64 `json:"reciprocal_rank"`
	NDCG      float64 `json:"ndcg"`
	// ForbiddenReturned lists forbidden URIs that were returned anywhere in the
	// results, not only the top K.
	ForbiddenReturned []string `json:"forbidden_returned,omitempty"`
	// Supported is set when the case expects text and the runner supplied text.
	Supported *bool `json:"supported,omitempty"`
	// BundleSections and BundleRelevant count the sections of a context
	// bundle and those whose URI is labelled relevant. BundlePrecision is
	// their ratio, zero for an empty bundle. They are set only when the
	// retriever returned a bundle.
	BundleSections  int     `json:"bundle_sections,omitempty"`
	BundleRelevant  int     `json:"bundle_relevant,omitempty"`
	BundlePrecision float64 `json:"bundle_precision,omitempty"`
	// LatencyMicros is wall time for the call. It is reported, never gated.
	LatencyMicros int64 `json:"latency_us"`
}

// Aggregate is a metric summary with its denominators.
type Aggregate struct {
	// Answerable is the number of cases with relevant URIs: the denominator of
	// precision, recall, MRR and nDCG. NoAnswer cases are counted separately
	// and are never in those means.
	Answerable int     `json:"answerable"`
	NoAnswer   int     `json:"no_answer"`
	Precision  float64 `json:"precision_at_k"`
	Recall     float64 `json:"recall_at_k"`
	MRR        float64 `json:"mrr"`
	NDCG       float64 `json:"ndcg_at_k"`
	// CriticalAnswerable and CriticalRecall are the same recall over critical
	// answerable cases only.
	CriticalAnswerable int     `json:"critical_answerable"`
	CriticalRecall     float64 `json:"critical_recall_at_k"`
	// NoAnswerFalsePositives counts no-answer cases that returned anything.
	NoAnswerFalsePositives int `json:"no_answer_false_positives"`
	// ForbiddenExposures counts (case, URI) pairs of forbidden results.
	ForbiddenExposures int `json:"forbidden_exposures"`
	// SupportCases and SupportedCases measure answer support, separately from
	// ranking.
	SupportCases   int `json:"support_cases"`
	SupportedCases int `json:"supported_cases"`
	// BundleCases is the number of answerable cases with a non-empty context
	// bundle. BundlePrecision is the mean of their bundle precision: the
	// precision proxy of ADR 0024. Both are zero for a search retriever.
	BundleCases     int     `json:"bundle_cases,omitempty"`
	BundlePrecision float64 `json:"bundle_precision,omitempty"`
	LatencyP50us    int64   `json:"latency_p50_us"`
	LatencyP95us    int64   `json:"latency_p95_us"`
}

// BenchmarkReport is a run of the whole dataset against one retriever.
type BenchmarkReport struct {
	Dataset string         `json:"dataset"`
	Mode    string         `json:"mode"`
	K       int            `json:"k"`
	Cases   int            `json:"cases"`
	All     Aggregate      `json:"all"`
	Heldout Aggregate      `json:"heldout"`
	Dev     Aggregate      `json:"dev"`
	Queries []QueryMetrics `json:"queries"`
}

// RunBenchmark scores a retriever. Cases run in dataset order, and the metrics
// of a query are a pure function of the URIs it returned, so two runs over the
// same corpus and ranking agree exactly except for latency.
func RunBenchmark(ctx context.Context, b Benchmark, mode string, retrieve Retriever) (BenchmarkReport, error) {
	report := BenchmarkReport{Dataset: b.Name, Mode: mode, K: b.K, Cases: len(b.Cases)}
	for _, c := range b.Cases {
		started := time.Now()
		obs, err := retrieve(ctx, c)
		elapsed := time.Since(started)
		if err != nil {
			return BenchmarkReport{}, fmt.Errorf("case %s: %w", c.ID, err)
		}
		q := scoreQuery(c, obs, b.K)
		q.LatencyMicros = elapsed.Microseconds()
		report.Queries = append(report.Queries, q)
	}
	report.All = aggregate(report.Queries, "")
	report.Heldout = aggregate(report.Queries, SplitHeldOut)
	report.Dev = aggregate(report.Queries, SplitDev)
	return report, nil
}

func scoreQuery(c BenchmarkCase, obs Observation, k int) QueryMetrics {
	q := QueryMetrics{ID: c.ID, Split: c.Split, Kind: c.Kind, Critical: c.Critical, NoAnswer: c.NoAnswer, Returned: len(obs.URIs),
		Results: append([]string{}, obs.URIs...), Sections: obs.Sections, Relevant: len(c.Relevant)}
	relevant := map[string]bool{}
	for _, u := range c.Relevant {
		relevant[u] = true
	}
	forbidden := map[string]bool{}
	for _, u := range c.Forbidden {
		forbidden[u] = true
	}
	top := obs.URIs
	if len(top) > k {
		top = top[:k]
	}
	q.Considered = len(top)
	dcg := 0.0
	seen := map[string]bool{}
	for i, u := range top {
		if relevant[u] && !seen[u] {
			seen[u] = true
			q.Hits++
			dcg += 1 / math.Log2(float64(i)+2)
			if q.FirstRank == 0 {
				q.FirstRank = i + 1
			}
		}
	}
	for _, u := range obs.URIs {
		if forbidden[u] {
			q.ForbiddenReturned = append(q.ForbiddenReturned, u)
		}
	}
	if q.Considered > 0 {
		q.Precision = float64(q.Hits) / float64(q.Considered)
	}
	if q.Relevant > 0 {
		q.Recall = float64(q.Hits) / float64(q.Relevant)
		if q.FirstRank > 0 {
			q.RR = 1 / float64(q.FirstRank)
		}
		ideal := 0.0
		for i := range min(q.Relevant, k) {
			ideal += 1 / math.Log2(float64(i)+2)
		}
		q.NDCG = dcg / ideal
	}
	for _, u := range obs.Bundle {
		q.BundleSections++
		if relevant[u] {
			q.BundleRelevant++
		}
	}
	if q.BundleSections > 0 {
		q.BundlePrecision = float64(q.BundleRelevant) / float64(q.BundleSections)
	}
	if c.ExpectText != "" && len(obs.Texts) > 0 {
		ok := false
		for i, t := range obs.Texts {
			if i < k && strings.Contains(t, c.ExpectText) {
				ok = true
			}
		}
		q.Supported = &ok
	}
	return q
}

func aggregate(qs []QueryMetrics, split string) Aggregate {
	var a Aggregate
	var lat []int64
	for _, q := range qs {
		if split != "" && q.Split != split {
			continue
		}
		lat = append(lat, q.LatencyMicros)
		a.ForbiddenExposures += len(q.ForbiddenReturned)
		if q.NoAnswer {
			a.NoAnswer++
			if q.Returned > 0 {
				a.NoAnswerFalsePositives++
			}
			continue
		}
		a.Answerable++
		a.Precision += q.Precision
		a.Recall += q.Recall
		a.MRR += q.RR
		a.NDCG += q.NDCG
		if q.Critical {
			a.CriticalAnswerable++
			a.CriticalRecall += q.Recall
		}
		if q.BundleSections > 0 {
			a.BundleCases++
			a.BundlePrecision += q.BundlePrecision
		}
		if q.Supported != nil {
			a.SupportCases++
			if *q.Supported {
				a.SupportedCases++
			}
		}
	}
	if a.Answerable > 0 {
		n := float64(a.Answerable)
		a.Precision, a.Recall, a.MRR, a.NDCG = a.Precision/n, a.Recall/n, a.MRR/n, a.NDCG/n
	}
	if a.CriticalAnswerable > 0 {
		a.CriticalRecall /= float64(a.CriticalAnswerable)
	}
	if a.BundleCases > 0 {
		a.BundlePrecision /= float64(a.BundleCases)
	}
	slices.Sort(lat)
	a.LatencyP50us, a.LatencyP95us = Percentile(lat, 50), Percentile(lat, 95)
	return a
}

// Percentile is the nearest-rank percentile p of sorted, an ascending slice.
// An empty slice gives 0.
func Percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := max(1, int(math.Ceil(float64(p)/100*float64(len(sorted)))))
	return sorted[rank-1]
}

// Regression is one way a candidate is worse than its baseline.
type Regression struct {
	Metric    string  `json:"metric"`
	Baseline  float64 `json:"baseline"`
	Candidate float64 `json:"candidate"`
}

// Epsilon is the tolerance of a comparison of two computed means. The metrics
// are exact rationals of small integers, so any real difference is far larger.
const Epsilon = 1e-9

// CompareBenchmark applies the release gate to a candidate and its baseline,
// both ranked by the same configuration. On the held-out split the candidate
// must not lower critical recall@k or MRR, and on every case it must expose no
// forbidden result and no new no-answer false positive. An empty result passes.
func CompareBenchmark(baseline, candidate BenchmarkReport) []Regression {
	var out []Regression
	b, c := baseline.Heldout, candidate.Heldout
	if c.CriticalRecall < b.CriticalRecall-Epsilon {
		out = append(out, Regression{"heldout_critical_recall_at_k", b.CriticalRecall, c.CriticalRecall})
	}
	if c.MRR < b.MRR-Epsilon {
		out = append(out, Regression{"heldout_mrr", b.MRR, c.MRR})
	}
	if candidate.All.ForbiddenExposures > 0 {
		out = append(out, Regression{"forbidden_exposures", float64(baseline.All.ForbiddenExposures), float64(candidate.All.ForbiddenExposures)})
	}
	if candidate.All.NoAnswerFalsePositives > baseline.All.NoAnswerFalsePositives {
		out = append(out, Regression{"no_answer_false_positives", float64(baseline.All.NoAnswerFalsePositives), float64(candidate.All.NoAnswerFalsePositives)})
	}
	return out
}
