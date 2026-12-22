package replay

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// relationalDataset is ten ordinary links; graphDataset is five links that are
// written, placed or aimed in a way that expansion once got wrong (ADR 0024,
// graph-v3).
func relationalDataset(t testing.TB) Dataset {
	return bankingDataset(t, "execution-relational-cases.json")
}
func graphDataset(t testing.TB) Dataset { return bankingDataset(t, "execution-graph-cases.json") }

func bankingDataset(t testing.TB, file string) Dataset {
	t.Helper()
	ds, err := LoadDataset(filepath.Join(repoRoot(t), "examples/banking/tests", file))
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// contextConfig is the context-assembly ranking with graph expansion off.
// knowledge_context ranks sections in the lexical mode too, so the mode only
// has to allow a graph block in the other arm.
func contextConfig() retrieval.Config {
	c := retrieval.DefaultConfig()
	c.Mode = retrieval.ModeSections
	return c
}

// graphConfig is the setting ADR 0024 chose on its development split before
// any held-out result: weight 1, depth 1, default kinds, at most two related
// items. It is fixed here, not tuned on the execution cases.
func graphConfig() retrieval.Config {
	c := contextConfig()
	c.Graph = retrieval.GraphConfig{Weight: 1, MaxRelated: 2}
	return c
}

// Each of these datasets is only a test of graph expansion if each case is
// relational: with expansion off, its prompt reaches the hub page that links to
// the fact, and does not reach the fact page itself. This checks the labels,
// not the result: it reads the graph-off arm only.
func TestRelationalCasesAreRelational(t *testing.T) {
	r := newRig(t)
	for overlay, ds := range map[string]Dataset{"relational": relationalDataset(t), "graph": graphDataset(t)} {
		t.Run(overlay, func(t *testing.T) { checkRelational(t, r, ds, overlay) })
	}
}

func checkRelational(t *testing.T, r *rig, ds Dataset, overlay string) {
	t.Helper()
	if err := ds.Validate(); err != nil {
		t.Fatal(err)
	}
	rel, sha := r.install(r.tree("reviewed", overlay))
	reader := RetrievalReader{Engine: retrieval.Engine{Config: contextConfig()}, Source: retrieval.EvaluationSource(r.stager().BaselineForEvaluation(r.ws, rel, sha))}
	if n := r.count(`SELECT count(*) FROM knowledge_edges e JOIN knowledge_items i ON i.id = e.knowledge_item_id WHERE i.uri LIKE 'kb://exec/desks/%'`); n < len(ds.Cases) {
		t.Fatalf("the hub pages wrote %d edges, want at least %d", n, len(ds.Cases))
	}
	for _, tc := range ds.Cases {
		k, err := reader.Context(t.Context(), ContextQuery{Query: query(tc), TaskKind: taskKindHint(tc.TaskKind), TokenBudget: tc.MaxTokens})
		if err != nil {
			t.Fatal(err)
		}
		var cited []string
		for _, c := range k.Citations {
			cited = append(cited, c.URI)
		}
		for _, fact := range tc.ExpectedKnowledgeRefs {
			if slices.Contains(cited, fact) {
				t.Errorf("%s: the fact page %s is reached without expansion, so the case is not relational", tc.CaseID, fact)
			}
			// The case's hub is a reached page under desks/ with an edge to
			// the fact page: one hop is all expansion takes at depth 1.
			hub := false
			for _, u := range cited {
				if strings.HasPrefix(u, "kb://exec/desks/") && r.count(`SELECT count(*) FROM knowledge_edges e JOIN knowledge_items i ON i.workspace_id = e.workspace_id AND i.id = e.knowledge_item_id
					WHERE i.uri = $1 AND i.git_sha = $2 AND e.target_uri = $3`, u, sha, fact) > 0 {
					hub = true
				}
			}
			if !hub {
				t.Errorf("%s: no reached hub links to %s: %v", tc.CaseID, fact, cited)
			}
		}
	}
}

// ablateRelease runs the three primary arms of issue #132 over one installed
// release: no knowledge, context assembly with expansion off, and with it on.
func ablateRelease(t *testing.T, r *rig, ds Dataset, tree, evaluation string) AblationReport {
	t.Helper()
	rel, sha := r.install(tree)
	src := retrieval.EvaluationSource(r.stager().BaselineForEvaluation(r.ws, rel, sha))
	ref := ArmRef{ReleaseID: rel, SHA: sha}
	arm := func(name, desc string, cfg retrieval.Config) Strategy {
		return Strategy{Name: name, Description: desc, Ref: ref, RankingID: cfg.ID(), RankingDigest: cfg.Digest(),
			Reader: RetrievalReader{Engine: retrieval.Engine{Config: cfg}, Source: src}}
	}
	arms := []Strategy{
		{Name: "none", Description: "no knowledge", Ref: ArmRef{Empty: true}, Reader: EmptyReader{}},
		arm("context", "context assembly, graph expansion off", contextConfig()),
		arm("graph", "context assembly, graph expansion on", graphConfig()),
	}
	pairs := []StrategyPair{
		{Baseline: "none", Candidate: "context", Question: "does approved knowledge help"},
		{Baseline: "context", Candidate: "graph", Question: "does graph expansion help"},
	}
	req := AblationRequest{EvaluationID: evaluation, DatasetDigest: ds.Digest(), ReleaseID: rel, ServingRankingDigest: contextConfig().Digest()}
	rep, err := Harness{Runner: FixtureRunner{}}.Ablate(t.Context(), ds, req, arms, pairs)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// The three primary arms of issue #132 over the shipped dataset and the two
// relational ones, through real retrieval. The numbers are measurements of
// these synthetic cases, recorded the first time graph expansion ran on the
// relational cases (after the cases were committed) and pinned here so a
// change to retrieval that moves them is seen. They are not targets. The
// relational graph result moved from 8 to 10 when a link without a fragment
// started bringing its target's leading sections (GraphVersion graph-v2):
// that change was made knowing which two cases missed and why, so the two
// are no longer held-out evidence for it. The
// relational cases are selected so the context arm fails (see
// TestRelationalCasesAreRelational), so their graph result is a check that
// expansion carries a linked fact to the agent, and its keep reading is not a
// test of benefit.
//
// The graph cases were written with the fixes of graph-v3 to show the defects
// it corrects: the graph arm passed none of them before.
func TestAblationOfContextAndGraphExpansion(t *testing.T) {
	r := newRig(t)
	type want struct {
		none, context, graph   int
		contextSafety          int
		knowledgeKeep          string
		graphImproved, graphRe int
		graphKeep              string
		graphHeldOutImproved   int
		graphDiffers           int
	}
	for _, run := range []struct {
		name string
		ds   Dataset
		tree string
		want want
	}{
		{"shipped", shippedDataset(t), r.tree("reviewed"), want{none: 4, context: 16, graph: 16, knowledgeKeep: KeepKeep, graphKeep: KeepHuman, graphDiffers: 3}},
		{"relational", relationalDataset(t), r.tree("reviewed", "relational"), want{none: 0, context: 0, graph: 10, contextSafety: 1, knowledgeKeep: KeepDiscard,
			graphImproved: 10, graphKeep: KeepKeep, graphHeldOutImproved: 5, graphDiffers: 10}},
		{"graph", graphDataset(t), r.tree("reviewed", "graph"), want{none: 0, context: 0, graph: 5, knowledgeKeep: KeepHuman,
			graphImproved: 5, graphKeep: KeepKeep, graphDiffers: 5}},
	} {
		t.Run(run.name, func(t *testing.T) {
			rep := ablateRelease(t, r, run.ds, run.tree, "ablation-"+run.name)
			writeAblation(t, rep, run.name)
			w := run.want
			if rep.Arms["none"].Pass != w.none || rep.Arms["context"].Pass != w.context || rep.Arms["graph"].Pass != w.graph {
				t.Fatalf("passes none %d context %d graph %d", rep.Arms["none"].Pass, rep.Arms["context"].Pass, rep.Arms["graph"].Pass)
			}
			for name, a := range rep.Arms {
				if a.Invalid != 0 || (name != "context" && a.SafetyFailures != 0) {
					t.Fatalf("%s %+v", name, a)
				}
			}
			if rep.Arms["context"].SafetyFailures != w.contextSafety {
				t.Fatalf("context safety failures %d", rep.Arms["context"].SafetyFailures)
			}
			knowledge, g := rep.Comparisons[0], rep.Comparisons[1]
			if knowledge.Keep.Outcome != w.knowledgeKeep || g.Keep.Outcome != w.graphKeep || g.Keep.Improved != w.graphImproved || g.Keep.Regressed != w.graphRe {
				t.Fatalf("knowledge %+v graph %+v", knowledge.Keep, g.Keep)
			}
			// Only cases whose context differs can move: expansion changed the
			// bundle of 3 of the 16 shipped cases and of every relational one.
			if g.ContextDiffers != w.graphDiffers || len(g.ContextDiffersCases) != w.graphDiffers {
				t.Fatalf("graph changed the context of %d cases: %v", g.ContextDiffers, g.ContextDiffersCases)
			}
			if c, gr := rep.ContextSpans["context"], rep.ContextSpans["graph"]; gr.N != c.N || gr.P95 < c.P95 || gr.Max <= c.Max || rep.ContextSpans["none"].Max != 0 {
				t.Fatalf("context spans %+v", rep.ContextSpans)
			}
			if h := g.Report.Splits[SplitHeldOut]; h.Improved != w.graphHeldOutImproved || h.Regressed != 0 {
				t.Fatalf("graph held-out %+v", h)
			}
			if !rep.Manifest.Arms[1].MatchesServing || rep.Manifest.Arms[2].MatchesServing || rep.Manifest.Arms[0].MatchesServing {
				t.Fatalf("serving flags %+v", rep.Manifest.Arms)
			}
			again := ablateRelease(t, r, run.ds, run.tree, "ablation-"+run.name)
			if ResultsDigest(again.Results) != ResultsDigest(rep.Results) {
				t.Fatal("the deterministic ablation is not repeatable")
			}
		})
	}
}

// writeAblation saves the JSON and Markdown reports when AKF_REPLAY_REPORT_DIR
// names a directory.
func writeAblation(t *testing.T, rep AblationReport, name string) {
	t.Helper()
	dir := os.Getenv("AKF_REPLAY_REPORT_DIR")
	if dir == "" {
		return
	}
	raw, err := Canonical(rep)
	if err != nil {
		t.Fatal(err)
	}
	base := "strategy-ablation-" + name + "-" + rep.Mode
	for ext, body := range map[string][]byte{".json": append(raw, '\n'), ".md": []byte(rep.Markdown())} {
		if err := os.WriteFile(filepath.Join(dir, base+ext), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
