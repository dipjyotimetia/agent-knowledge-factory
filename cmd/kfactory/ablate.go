package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type ablateFlags struct {
	replayFlags
	release    string
	strategies []string
}

func newEvalAblate(g *globals) *cobra.Command {
	var f ablateFlags
	cmd := &cobra.Command{
		Use: "ablate", Args: cobra.NoArgs,
		Example: `  kfactory eval ablate --dataset cases.json --strategies none,context`,
		Short:   "Compare retrieval strategies over one release on agent task outcomes (advisory)",
		Long: `Ablate runs the same task cases against several ways of reading one pinned
release, and compares them pairwise on task outcomes:

  none     no knowledge
  context  context assembly as the workspace serves it, graph expansion off
  graph    the same context assembly with graph expansion on (the workspace's
           SEARCH_GRAPH_* setting, or weight 1 and at most 2 related items)

It reports context against none (does approved knowledge help) and graph
against context (does graph expansion help), each with the paired difference,
a bootstrap interval over cases and the advisory sign test of ADR 0025. Every
arm reads the same release, so a difference is the effect of the strategy, not
of the knowledge.

The result is advisory. Ablate records nothing in the database, changes no
setting, gates no release and proves no gap. Re-run it with the same
--evaluation-id to reproduce a deterministic report (the id seeds the arm order
and the bootstrap). A live run is not resumable: an interrupted one is run
again from the start, within --max-model-calls.

The fixture runner is deterministic and makes no model call. Retrieval reads as
the workspace serves: a vector or hybrid-rrf workspace embeds the task prompts
with its configured provider, as replay does.
--runner model is live: it needs --live, curation.model.enabled with
allow_data_transfer, AKF_MODEL_API_KEY, --repetitions of 2 to 10 and
--max-model-calls large enough for the worst case (cases x repetitions x arms
x 4, the model's turns per trial).`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := f.checkRunner(); err != nil {
				return err
			}
			cfg, svc, db, err := openReplay(cmd, g)
			if err != nil {
				return err
			}
			defer db.Close()
			dataset := f.dataset
			if dataset == "" {
				dataset = cfg.ExecutionReplay.Dataset
			}
			if dataset == "" {
				return errors.New("name a dataset with --dataset or execution_replay.dataset")
			}
			ds, err := replay.LoadDataset(dataset)
			if err != nil {
				return fmt.Errorf("dataset: %w", err)
			}
			if ds, err = selectReplayCases(ds, f.heldOutOnly); err != nil {
				return err
			}
			strategies := make([]string, len(f.strategies))
			for i, s := range f.strategies {
				strategies[i] = strings.TrimSpace(s)
			}
			arms := len(strategies)
			if arms == 0 {
				arms = len(publication.AblationStrategies())
			}
			if err := checkAblationBudget(f, len(ds.Cases), arms); err != nil {
				return err
			}
			job := publication.AblationJob{EvaluationID: f.evaluationID, Dataset: ds, ReleaseID: f.release, Strategies: strategies, Repetitions: f.repetitions, SeedPolicy: f.seed}
			if job.EvaluationID == "" {
				job.EvaluationID = "ablation:" + uuid.NewString()
			}
			if f.runner == "model" {
				runner, err := runtime.ModelRunner(cfg, os.Getenv)
				if err != nil {
					return err
				}
				job.Runner = runner
			}
			report, err := svc.Ablate(cmd.Context(), job)
			if err != nil {
				if errors.Is(err, replay.ErrInvalidAblation) {
					return err
				}
				return friendlyReplay(err)
			}
			return writeAblation(cmd, f, report)
		},
	}
	cmd.Flags().StringVar(&f.release, "release", "", "release id every arm reads (default the active release)")
	cmd.Flags().StringSliceVar(&f.strategies, "strategies", nil, "comma-separated arms: none, context, graph (default all three)")
	fileFlag(cmd, &f.dataset, "dataset", "execution dataset (default execution_replay.dataset in the config)", "json")
	enumFlag(cmd, &f.runner, "runner", "fixture", "deterministic fixture runner, or a live model run (opt-in)", "fixture", "model")
	cmd.Flags().IntVar(&f.repetitions, "repetitions", 0, "repetitions per case and arm, 1 to 10 (default 1; a live run needs 2 to 10)")
	cmd.Flags().StringVar(&f.seed, "seed-policy", "none", "none, per-trial or fixed:<n>; recorded, and unsupported by most providers")
	cmd.Flags().StringVar(&f.evaluationID, "evaluation-id", "", "names the run; it seeds the arm order and the bootstrap")
	reportFormatFlag(cmd, &f.format)
	fileFlag(cmd, &f.out, "out", "write the report to this file instead of standard output")
	cmd.Flags().BoolVar(&f.live, "live", false, "confirm a live model run")
	cmd.Flags().BoolVar(&f.heldOutOnly, "held-out-only", false, "use only the cases marked held-out")
	cmd.Flags().IntVar(&f.maxModelCalls, "max-model-calls", 0, "required for a live run; admit it only if the worst-case call count fits")
	return cmd
}

// checkAblationBudget admits a live ablation only when its worst case fits
// the stated call budget: every arm calls the model, no-knowledge included,
// and a trial makes at most MaxModelTurns calls. An ablation keeps no durable trials, so
// the budget is per invocation.
func checkAblationBudget(f ablateFlags, cases, arms int) error {
	if f.runner != "model" {
		if f.maxModelCalls != 0 {
			return errors.New("--max-model-calls is only for --runner model")
		}
		return nil
	}
	if f.repetitions < 2 || f.repetitions > replay.MaxRepetitions {
		return errors.New("a live ablation needs --repetitions of 2 to 10")
	}
	worst := cases * f.repetitions * arms * replay.MaxModelTurns
	if f.maxModelCalls <= 0 || worst > f.maxModelCalls {
		return fmt.Errorf("a live ablation needs up to %d model calls; --max-model-calls is %d", worst, f.maxModelCalls)
	}
	return nil
}

func writeAblation(cmd *cobra.Command, f ablateFlags, report replay.AblationReport) error {
	if f.format == formatMarkdown {
		return writeReport(cmd, f.out, []byte(report.Markdown()))
	}
	raw, err := replay.Canonical(report)
	if err != nil {
		return err
	}
	return writeReport(cmd, f.out, append(raw, '\n'))
}
