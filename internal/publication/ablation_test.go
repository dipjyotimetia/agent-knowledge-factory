package publication

import (
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func TestAblationArmsDifferOnlyInTheGraphBlock(t *testing.T) {
	serving := retrieval.Engine{Config: retrieval.DefaultConfig()}
	arms, pairs, err := ablationArms(serving, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(arms) != 3 || arms[0].strategy.Name != StrategyNone || !arms[0].strategy.Ref.Empty || arms[1].strategy.Name != StrategyContext || arms[2].strategy.Name != StrategyGraph {
		t.Fatalf("%+v", arms)
	}
	off, on := arms[1].config, arms[2].config
	if off.Mode != retrieval.ModeSections || on.Mode != retrieval.ModeSections || !off.Graph.IsZero() {
		t.Fatalf("context arm %+v", off)
	}
	if on.Graph.Weight != DefaultAblationGraph.Weight || on.Graph.MaxRelated != DefaultAblationGraph.MaxRelated {
		t.Fatalf("graph arm %+v", on.Graph)
	}
	on.Graph = retrieval.GraphConfig{}
	if on.Digest() != off.Digest() || arms[1].strategy.RankingDigest == arms[2].strategy.RankingDigest {
		t.Fatal("the context and graph arms must differ in the graph block and nothing else")
	}
	if len(pairs) != 2 || pairs[0] != (replay.StrategyPair{Baseline: StrategyNone, Candidate: StrategyContext, Question: "does approved knowledge help"}) ||
		pairs[1].Baseline != StrategyContext || pairs[1].Candidate != StrategyGraph {
		t.Fatalf("%+v", pairs)
	}
	// A workspace that serves expansion is ablated with its own setting, and
	// its context arm turns it off.
	cfg := retrieval.DefaultConfig()
	cfg.Mode = retrieval.ModeSections
	cfg.Graph = retrieval.GraphConfig{Weight: 2, Depth: 2, MaxRelated: 4}
	arms, _, err = ablationArms(retrieval.Engine{Config: cfg}, []string{StrategyGraph, StrategyContext})
	if err != nil {
		t.Fatal(err)
	}
	if arms[0].strategy.Name != StrategyContext || !arms[0].config.Graph.IsZero() || arms[1].config.Graph.Weight != 2 || arms[1].config.Graph.Depth != 2 || arms[1].strategy.RankingDigest != cfg.Digest() {
		t.Fatalf("%+v", arms)
	}
	_, pairs, err = ablationArms(serving, []string{StrategyNone, StrategyGraph})
	if err != nil || len(pairs) != 1 || pairs[0].Baseline != StrategyNone || pairs[0].Candidate != StrategyGraph {
		t.Fatalf("%v %+v", err, pairs)
	}
	for _, names := range [][]string{{"vector"}, {StrategyNone, StrategyNone}} {
		if _, _, err := ablationArms(serving, names); !errors.Is(err, replay.ErrInvalidAblation) {
			t.Fatalf("%v: %v", names, err)
		}
	}
}
