package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// gateBenchmark writes a labelled benchmark over the three fixture pages. It
// has the shape and the minimum counts of the real dataset.
func gateBenchmark(t *testing.T) string {
	t.Helper()
	all := []string{"kb://release/alpha", "kb://release/beta", "kb://release/gamma"}
	kinds := []string{evaluations.KindIdentifier, evaluations.KindParaphrase, evaluations.KindAmbiguous, evaluations.KindStale, evaluations.KindMultiDomain}
	b := evaluations.Benchmark{Version: 1, Name: "gate-fixture", Corpus: ".", Clock: "2026-11-30T00:00:00Z", K: 5}
	for i := 0; i < 30; i++ {
		split := evaluations.SplitDev
		if i%2 == 1 {
			split = evaluations.SplitHeldOut
		}
		b.Cases = append(b.Cases, evaluations.BenchmarkCase{ID: fmt.Sprintf("c%02d", i), Split: split, Kind: kinds[i%len(kinds)], Critical: i%3 == 0,
			Query: []string{"pipeline protocol", "protocol marker", "pipeline marker teal"}[i%3], Relevant: all})
	}
	b.Cases = append(b.Cases, evaluations.BenchmarkCase{ID: "none", Split: evaluations.SplitHeldOut, Kind: evaluations.KindNoAnswer, Query: "kubernetes pod autoscaling", NoAnswer: true})
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "retrieval-cases.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 34-D: the candidate gate runs the labelled benchmark on the candidate's own
// private index and on the pinned baseline, with one ranking configuration. A
// candidate that deletes relevant pages is rejected as a critical retrieval
// regression. The same candidate passes without the benchmark, and a harmless
// edit passes with it.
func Test34DGateRejectsABenchmarkRegressionOfTheCandidate(t *testing.T) {
	svc, base, files := publicationFixture(t)
	ctx := context.Background()
	svc.RetrievalCasesPath = gateBenchmark(t)

	same := map[string]string{}
	for k, v := range files {
		same[k] = v
	}
	same["alpha.md"] += "\nA harmless trailing note.\n"
	if receipt, err := svc.EvaluateCandidate(ctx, "", base.SHA, same); err != nil || receipt.Outcome != "passed" {
		t.Fatalf("a harmless edit was rejected: %+v %v", receipt, err)
	}

	shrunk := map[string]string{"index.md": files["index.md"], "alpha.md": files["alpha.md"]}
	receipt, err := svc.EvaluateCandidate(ctx, "", base.SHA, shrunk)
	if !errors.Is(err, ErrRejected) || receipt.Reason != "critical-retrieval" {
		t.Fatalf("a candidate that deletes relevant pages: %+v %v", receipt, err)
	}

	// Without the benchmark the same tree is not a regression of the older suite,
	// so the rejection above came from the benchmark and from nothing else.
	plain := *svc
	plain.RetrievalCasesPath = ""
	if receipt, err := plain.EvaluateCandidate(ctx, "", base.SHA, shrunk); err != nil || receipt.Outcome != "passed" {
		t.Fatalf("the benchmark was not the cause: %+v %v", receipt, err)
	}
}

// 34-D: the benchmark and the ranking configuration are part of what a receipt
// was evaluated against. Adding the benchmark or changing the ranking changes
// the dataset or evaluator digest, so an old receipt is not reused. Every
// configuration, the default included, uses the v3 evaluator identifier.
func Test34DReceiptsBindTheBenchmarkAndTheRankingConfiguration(t *testing.T) {
	svc, _, _ := publicationFixture(t)
	plainDataset, _, err := svc.dataset()
	if err != nil {
		t.Fatal(err)
	}
	plain := svc.evaluator()
	if want := Digest(fmt.Appendf(nil, "retrieval-v3/top-3/%s/bench=false", retrieval.DefaultConfig().Digest())); plain != want {
		t.Fatalf("the default evaluator identifier is not the v3 form: %s", plain)
	}
	svc.RetrievalCasesPath = gateBenchmark(t)
	withBench, _, err := svc.dataset()
	if err != nil || withBench == plainDataset {
		t.Fatalf("the dataset digest ignores the benchmark: %v", err)
	}
	if svc.evaluator() == plain {
		t.Fatal("the evaluator identifier ignores the benchmark")
	}
	benchEvaluator := svc.evaluator()
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc.Retrieval = retrieval.Engine{Config: cfg}
	if svc.evaluator() == benchEvaluator {
		t.Fatal("the evaluator identifier ignores the ranking mode")
	}
	cfg.MinCoverage = 0.9
	svc.Retrieval = retrieval.Engine{Config: cfg}
	changed := svc.evaluator()
	cfg.MinCoverage = 0.5
	svc.Retrieval = retrieval.Engine{Config: cfg}
	if changed == svc.evaluator() {
		t.Fatal("the evaluator identifier ignores the coverage threshold")
	}
	// A malformed benchmark is a gate failure, never a skipped check.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.RetrievalCasesPath = bad
	if _, err := svc.benchmark(); !errors.Is(err, ErrRejected) {
		t.Fatalf("an invalid benchmark: %v", err)
	}
}

// 34-D: with section ranking configured the gate scores both sides with it.
func Test34DGateScoresBothSidesWithTheConfiguredRanking(t *testing.T) {
	svc, base, files := publicationFixture(t)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc.Retrieval = retrieval.Engine{Config: cfg}
	svc.Index.SectionBytes = cfg.SectionBytes
	svc.RetrievalCasesPath = gateBenchmark(t)
	ctx := context.Background()
	shrunk := map[string]string{"index.md": files["index.md"], "alpha.md": files["alpha.md"]}
	if receipt, err := svc.EvaluateCandidate(ctx, "", base.SHA, shrunk); !errors.Is(err, ErrRejected) || receipt.Reason != "critical-retrieval" {
		t.Fatalf("section ranking: %+v %v", receipt, err)
	}
	same := map[string]string{}
	for k, v := range files {
		same[k] = v
	}
	if receipt, err := svc.EvaluateCandidate(ctx, "", base.SHA, same); err != nil || receipt.Outcome != "passed" {
		t.Fatalf("an unchanged tree: %+v %v", receipt, err)
	}
}

type specEmbedder struct{ spec index.EmbeddingSpec }

func (s specEmbedder) Spec() index.EmbeddingSpec { return s.spec }
func (specEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("not used")
}

// A vector ranking is bound to the embedding space: another model, version or
// dimension is another evaluator.
func TestEvaluatorDigestBindsTheEmbeddingModel(t *testing.T) {
	svc, _, _ := publicationFixture(t)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeVector
	digest := func(model, version string, dim int) string {
		svc.Retrieval = retrieval.Engine{Config: cfg, Embedder: specEmbedder{index.EmbeddingSpec{Model: model, Version: version, Dim: dim}}}
		return svc.evaluator()
	}
	base := digest("m1", "v1", 8)
	if base != digest("m1", "v1", 8) {
		t.Fatal("the digest is not stable")
	}
	for name, other := range map[string]string{"model": digest("m2", "v1", 8), "version": digest("m1", "v2", 8), "dimension": digest("m1", "v1", 16)} {
		if other == base {
			t.Fatalf("the evaluator digest ignores the embedding %s", name)
		}
	}
}

// The gate compares arms only when both ranked in the same mode and the
// vector path did not degrade on one side alone.
func TestGateArmNotesModeAndVectorDegradation(t *testing.T) {
	a := arm{modes: map[string]bool{}}
	a.note(retrieval.SearchResponse{Mode: "vector"})
	if a.degraded || len(a.modes) != 1 {
		t.Fatalf("%+v", a)
	}
	a.note(retrieval.SearchResponse{Mode: "sections", Warnings: []string{"vector-unavailable:no-embeddings"}})
	if !a.degraded || len(a.modes) != 2 {
		t.Fatalf("%+v", a)
	}
	b := arm{modes: map[string]bool{}}
	// New candidate sections are embedded only after promotion, so an
	// incomplete index must not block the gate.
	b.note(retrieval.SearchResponse{Mode: "vector", Warnings: []string{"vector-index-incomplete"}})
	if b.degraded {
		t.Fatalf("%+v", b)
	}
}
