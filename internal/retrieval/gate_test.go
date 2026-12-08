package retrieval_test

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// corpusFiles reads the benchmark corpus as a file map a candidate can change.
func corpusFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path) // #nosec G304 -- repository fixture
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func clone(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

// 34-D: a new, a deleted and a reordered document each change what a candidate
// returns, and the benchmark gate, run against the pinned baseline with one
// configuration, flags exactly the changes that make retrieval worse. The
// per-query metrics and denominators it compares are exact.
func Test34DGateDetectsNewDeletedAndReorderedDocuments(t *testing.T) {
	b, corpus := benchDataset(t)
	r, releaseID, sha := benchRig(t, b, corpus)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc := r.reader(cfg)
	e := retrieval.Engine{Config: cfg}
	ctx := t.Context()
	run := func(src retrieval.Source) evaluations.BenchmarkReport {
		t.Helper()
		rep, err := evaluations.RunBenchmark(ctx, b, "sections", retriever(e, src, b.K, nil))
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	baseline := run(retrieval.EvaluationSource(svc.BaselineForEvaluation(r.ws, releaseID, sha)))
	if baseline.All.Answerable != 41 || baseline.All.NoAnswer != 8 || baseline.Cases != 49 {
		t.Fatalf("denominators: %+v", baseline.All)
	}
	files := corpusFiles(t, corpus)
	candidate := func(mutate func(map[string]string)) evaluations.BenchmarkReport {
		t.Helper()
		next := clone(files)
		mutate(next)
		return run(retrieval.EvaluationSource(r.candidate(svc, next)))
	}
	perQuery := func(rep evaluations.BenchmarkReport) string {
		var parts []string
		for _, q := range rep.Queries {
			parts = append(parts, q.ID+"="+strings.Join(q.Results, "+")+"|"+strings.Join(q.Sections, "+"))
		}
		return strings.Join(parts, ";")
	}

	// The same tree, staged as a private candidate, is the baseline exactly.
	same := candidate(func(map[string]string) {})
	if perQuery(same) != perQuery(baseline) || len(evaluations.CompareBenchmark(baseline, same)) != 0 {
		t.Fatalf("an unchanged candidate differs from its baseline")
	}

	// Deleted: removing the page that answers a critical held-out query lowers recall.
	deleted := candidate(func(f map[string]string) { delete(f, "events/movement-lifecycle.md") })
	regs := evaluations.CompareBenchmark(baseline, deleted)
	if len(regs) == 0 || deleted.Heldout.CriticalRecall >= baseline.Heldout.CriticalRecall {
		t.Fatalf("a deleted document was not detected: %+v", regs)
	}
	if perQuery(deleted) == perQuery(baseline) {
		t.Fatal("a deleted document changed no result")
	}

	// New: pages that match an identifier exactly displace the right answer.
	added := candidate(func(f map[string]string) {
		for i := range 6 {
			name := "events/distractor-" + string(rune('a'+i)) + ".md"
			f[name] = "---\ntype: Note\ntitle: money.amount reference " + string(rune('a'+i)) + "\nstatus: stable\nx-akf-domain: events\nx-akf-review-due: \"2027-06-01\"\n---\n\n# money.amount\n\nmoney.amount money.amount money.amount notes for amount.\n"
		}
	})
	regs = evaluations.CompareBenchmark(baseline, added)
	if len(regs) == 0 || perQuery(added) == perQuery(baseline) {
		t.Fatalf("new documents were not detected: %+v", regs)
	}

	// Reordered: moving sections inside a page changes its section identifiers and
	// the citation spans, and does not change which pages are returned, so the
	// gate does not call it a regression.
	reordered := candidate(func(f map[string]string) {
		f["events/movement-lifecycle.md"] = strings.Replace(f["events/movement-lifecycle.md"], "# Contract\n\nTopic `movement-lifecycle-v1` is produced by the transactions-service outbox.\nEach record is one state change of one movement.\nSee [the field list](/events/movement-fields.md) and [dead letters](/events/dead-letter.md).\n\n", "", 1)
		f["events/movement-lifecycle.md"] += "\n# Contract\n\nTopic `movement-lifecycle-v1` is produced by the transactions-service outbox.\nEach record is one state change of one movement.\nSee [the field list](/events/movement-fields.md) and [dead letters](/events/dead-letter.md).\n"
	})
	var changedSections bool
	for i, q := range reordered.Queries {
		if strings.Join(q.Results, ",") != strings.Join(baseline.Queries[i].Results, ",") {
			t.Fatalf("a reorder changed the pages returned for %s", q.ID)
		}
		if strings.Join(q.Sections, ",") != strings.Join(baseline.Queries[i].Sections, ",") {
			changedSections = true
		}
	}
	if !changedSections {
		t.Fatal("a reorder changed no section identifier")
	}
	if regs := evaluations.CompareBenchmark(baseline, reordered); len(regs) != 0 {
		t.Fatalf("a harmless reorder was flagged: %+v", regs)
	}

	// Forbidden: renewing a page the dataset says must never be returned is an
	// exposure the gate refuses, whatever it does to recall.
	renewed := candidate(func(f map[string]string) {
		f["payments/payment-limits-2023.md"] = strings.Replace(f["payments/payment-limits-2023.md"], "2026-01-15", "2027-06-01", 1)
	})
	if renewed.All.ForbiddenExposures == 0 {
		t.Fatal("a renewed stale page was not exposed")
	}
	regs = evaluations.CompareBenchmark(baseline, renewed)
	found := false
	for _, reg := range regs {
		found = found || reg.Metric == "forbidden_exposures"
	}
	if !found {
		t.Fatalf("the exposure was not flagged: %+v", regs)
	}
}

// 34-D: the withdrawn page of the dataset stays denied in a candidate that keeps
// its text, so a candidate cannot reintroduce it.
func Test34DWithdrawnTextStaysDeniedInACandidate(t *testing.T) {
	b, corpus := benchDataset(t)
	r, _, _ := benchRig(t, b, corpus)
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	svc := r.reader(cfg)
	e := retrieval.Engine{Config: cfg}
	cand := retrieval.EvaluationSource(r.candidate(svc, corpusFiles(t, corpus)))
	res, err := e.Search(t.Context(), cand, retrieval.SearchRequest{Query: "transfer above 1,000 AUD approved without fraud review"})
	if err != nil || contains(uris(res.Results), "kb://bench/fraud/withdrawn-rule") {
		t.Fatalf("a candidate served the withdrawn text: %+v %v", res.Results, err)
	}
}
