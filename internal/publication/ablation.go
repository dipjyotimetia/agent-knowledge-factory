package publication

import (
	"context"
	"fmt"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// Strategy arms an ablation can run. Each reads the same pinned release.
const (
	// StrategyNone is the explicit no-knowledge arm.
	StrategyNone = "none"
	// StrategyContext is context assembly as the workspace serves it, with
	// graph expansion off.
	StrategyContext = "context"
	// StrategyGraph is the same context assembly with graph expansion on.
	StrategyGraph = "graph"
)

// AblationStrategies lists the arms in the order a report shows them.
func AblationStrategies() []string { return []string{StrategyNone, StrategyContext, StrategyGraph} }

// DefaultAblationGraph is the graph setting the graph arm uses when the
// workspace serves none: the one ADR 0024 chose on its development split
// before any held-out result (weight 1, depth 1, default kinds, at most two
// related items).
var DefaultAblationGraph = retrieval.GraphConfig{Weight: 1, MaxRelated: 2}

// AblationJob is one strategy ablation over one release.
type AblationJob struct {
	EvaluationID string
	Dataset      replay.Dataset
	Runner       replay.Runner
	// ReleaseID is the release every arm reads. Empty reads the active
	// release.
	ReleaseID   string
	Strategies  []string
	Repetitions int
	SeedPolicy  string
}

// Ablate runs a dataset against retrieval strategies over one pinned release
// and compares them pairwise: context against none (does approved knowledge
// help) and graph against context (does graph expansion help), or graph
// against none when context is not run. It is advisory. It records nothing,
// changes no setting, gates no release and proves no gap, so it needs no
// receipt: the report is the whole result.
func (s *Service) Ablate(ctx context.Context, job AblationJob) (replay.AblationReport, error) {
	if s.DB == nil || s.Index == nil {
		return replay.AblationReport{}, ErrRejected
	}
	runner := job.Runner
	if runner == nil {
		runner = replay.FixtureRunner{}
	}
	releaseID := job.ReleaseID
	if releaseID == "" {
		base, err := s.Baseline(ctx)
		if err != nil {
			return replay.AblationReport{}, err
		}
		if base.ReleaseID == "" {
			return replay.AblationReport{}, fmt.Errorf("%w: the workspace has no active release", ErrReplayTarget)
		}
		releaseID = base.ReleaseID
	}
	rel, err := s.release(ctx, releaseID)
	if err != nil {
		return replay.AblationReport{}, err
	}
	serving := s.engine()
	arms, pairs, err := ablationArms(serving, job.Strategies)
	if err != nil {
		return replay.AblationReport{}, err
	}
	src := retrieval.EvaluationSource(s.Index.BaselineForEvaluation(s.Workspace, releaseID, rel.sha))
	ref := replay.ArmRef{ReleaseID: releaseID, SHA: rel.sha, TreeDigest: rel.tree}
	for i := range arms {
		if arms[i].strategy.Ref.Empty {
			continue
		}
		engine := serving
		engine.Config = arms[i].config
		arms[i].strategy.Ref = ref
		arms[i].strategy.Reader = replay.RetrievalReader{Engine: engine, Source: src}
	}
	strategies := make([]replay.Strategy, len(arms))
	for i, a := range arms {
		strategies[i] = a.strategy
	}
	req := replay.AblationRequest{EvaluationID: job.EvaluationID, DatasetDigest: job.Dataset.Digest(), ReleaseID: releaseID,
		SeedPolicy: job.SeedPolicy, Repetitions: job.Repetitions, ServingRankingDigest: contextServing(serving.Config).Digest()}
	return replay.Harness{Runner: runner}.Ablate(ctx, job.Dataset, req, strategies, pairs)
}

// contextServing is the serving configuration as context assembly reads it.
// knowledge_context ranks sections in the lexical mode too, so a lexical mode
// is written as sections: the context arm of a lexical workspace is then what
// its agents read today, and matches_serving says so.
func contextServing(cfg retrieval.Config) retrieval.Config {
	if cfg.Mode == retrieval.ModeLexical {
		cfg.Mode = retrieval.ModeSections
	}
	return cfg
}

type ablationArm struct {
	strategy replay.Strategy
	config   retrieval.Config
}

// ablationArms builds the named arms from the serving engine and the
// comparisons between them. The context and graph arms differ only in the
// graph block: a lexical serving mode is read as sections, because context
// assembly ranks sections in every mode and a graph block needs a section
// mode to validate.
func ablationArms(serving retrieval.Engine, names []string) ([]ablationArm, []replay.StrategyPair, error) {
	if len(names) == 0 {
		names = AblationStrategies()
	}
	want := map[string]bool{}
	for _, n := range names {
		if !slices.Contains(AblationStrategies(), n) {
			return nil, nil, fmt.Errorf("%w: unknown strategy %q (want none, context or graph)", replay.ErrInvalidAblation, n)
		}
		if want[n] {
			return nil, nil, fmt.Errorf("%w: strategy %q is named twice", replay.ErrInvalidAblation, n)
		}
		want[n] = true
	}
	base := contextServing(serving.Config)
	off := base
	off.Graph = retrieval.GraphConfig{}
	on := base
	if on.Graph.IsZero() {
		on.Graph = DefaultAblationGraph
	}
	var arms []ablationArm
	for _, n := range AblationStrategies() {
		if !want[n] {
			continue
		}
		switch n {
		case StrategyNone:
			arms = append(arms, ablationArm{strategy: replay.Strategy{Name: n, Description: "no knowledge", Ref: replay.ArmRef{Empty: true}, Reader: replay.EmptyReader{}}})
		case StrategyContext:
			arms = append(arms, ablationArm{strategy: replay.Strategy{Name: n, Description: "context assembly, graph expansion off", RankingID: off.ID(), RankingDigest: off.Digest()}, config: off})
		case StrategyGraph:
			if err := on.Validate(); err != nil {
				return nil, nil, fmt.Errorf("%w: graph arm: %w", replay.ErrInvalidAblation, err)
			}
			arms = append(arms, ablationArm{strategy: replay.Strategy{Name: n, Description: "context assembly, graph expansion on", RankingID: on.ID(), RankingDigest: on.Digest()}, config: on})
		}
	}
	var pairs []replay.StrategyPair
	switch {
	case want[StrategyContext] && want[StrategyNone]:
		pairs = append(pairs, replay.StrategyPair{Baseline: StrategyNone, Candidate: StrategyContext, Question: "does approved knowledge help"})
	case want[StrategyGraph] && want[StrategyNone] && !want[StrategyContext]:
		pairs = append(pairs, replay.StrategyPair{Baseline: StrategyNone, Candidate: StrategyGraph, Question: "does approved knowledge with graph expansion help"})
	}
	if want[StrategyGraph] && want[StrategyContext] {
		pairs = append(pairs, replay.StrategyPair{Baseline: StrategyContext, Candidate: StrategyGraph, Question: "does graph expansion help"})
	}
	return arms, pairs, nil
}
