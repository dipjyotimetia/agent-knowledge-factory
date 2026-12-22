package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// newReplayService builds the release service replay reads through. Tests
// replace it.
var newReplayService = func(cfg config.Config, db *postgres.DB) (*publication.Service, error) {
	return runtime.NewReplay(cfg, db, os.Getenv)
}

type replayFlags struct {
	baseline, candidate, dataset, runner string
	seed, evaluationID, format, out      string
	repetitions, maxModelCalls           int
	threshold                            float64
	live, empty, retrieval, heldOutOnly  bool
	gap, caseID                          string
}

// openReplay connects as the configured operator. Replay is a trusted operator
// and worker capability: it reads private candidates and pinned releases, which
// no agent token, HTTP route or MCP tool can.
func openReplay(cmd *cobra.Command, g *globals) (config.Config, *publication.Service, *postgres.DB, error) {
	cfg, db, err := g.operatorDB(cmd, "", false)
	if err != nil {
		return cfg, nil, nil, err
	}
	svc, err := newReplayService(cfg, db)
	if err != nil {
		db.Close()
		return cfg, nil, nil, err
	}
	return cfg, svc, db, nil
}

// checkRunner checks the flags that select a live model run, before anything
// is opened.
func (f *replayFlags) checkRunner() error {
	if f.runner == "model" && !f.live {
		return usagef("--runner model is a live run: pass --live to confirm it")
	}
	return nil
}

func friendlyReplay(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, publication.ErrReplayTarget):
		return errors.New("the baseline, candidate or release was not found for this workspace, or the candidate has expired")
	case errors.Is(err, replay.ErrIdempotencyConflict):
		return errors.New("this evaluation id was used with a different request")
	case errors.Is(err, replay.ErrDatasetDrift):
		return errors.New("the dataset or the fixtures drifted from the request")
	case errors.Is(err, replay.ErrConfigMismatch), errors.Is(err, replay.ErrInvalidRequest):
		return fmt.Errorf("invalid replay request: %w", err)
	case errors.Is(err, replay.ErrUnknownGap):
		return errors.New("this workspace has no such gap")
	case errors.Is(err, replay.ErrUnknownCase):
		return errors.New("the dataset has no such case")
	case errors.Is(err, replay.ErrNotFound):
		return errors.New("not found")
	}
	return err
}

func newEvalReplay(g *globals) *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use: "replay", Args: cobra.NoArgs,
		Short: "Replay agent tasks against a baseline release and a candidate or release, and report the paired result",
		Long: `Replay runs the same task cases with the same runner, tools, ranking and limits
against a pinned baseline release and a candidate (a staged candidate id, or
another release id), each arm reading only its own knowledge, and judges each
trial by independent checks on a synthetic world. It records every trial and a
receipt that binds the comparison to the exact baseline, candidate, dataset,
runner and configuration, and prints the report.

The fixture runner is deterministic, makes no model call and needs no network.
--runner model is live: it needs --live, curation.model.enabled with
allow_data_transfer, AKF_MODEL_API_KEY and an explicit --repetitions and
--pass-threshold, and its result is labelled live. Replay never runs a script
from a skill or a document, and it writes nothing to Git.

Re-running with the same --evaluation-id and request reuses the stored trials,
and an interrupted run resumes. Use --empty-baseline to compare against no
knowledge.`,
		Example: `  kfactory eval replay --baseline <release-id> --candidate <candidate-id> --dataset cases.json
  kfactory eval replay --empty-baseline --candidate <release-id> --dataset cases.json --format json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// An empty value, such as an unset shell variable, would otherwise
			// compare against no knowledge without saying so.
			if f.baseline == "" && !f.empty {
				return usagef("--baseline is empty: name a release, or use --empty-baseline")
			}
			if err := f.checkRunner(); err != nil {
				return err
			}
			if f.runner == "model" && (f.repetitions < 2 || f.threshold <= 0) {
				return usagef("a live run needs --repetitions of 2 to 10 and an explicit --pass-threshold")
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
			ds, err = selectReplayCases(ds, f.heldOutOnly)
			if err != nil {
				return err
			}
			if err := checkReplayBudget(f, len(ds.Cases)); err != nil {
				return err
			}
			job := publication.ReplayJob{EvaluationID: f.evaluationID, Dataset: ds, Repetitions: f.repetitions, SeedPolicy: f.seed, Actor: cfg.Operator.ActorID,
				Policy: replay.GatePolicy{PassThreshold: f.threshold}}
			if job.EvaluationID == "" {
				job.EvaluationID = "operator:" + uuid.NewString()
			}
			if f.runner == "model" {
				runner, err := runtime.ModelRunner(cfg, os.Getenv)
				if err != nil {
					return err
				}
				job.Runner = runner
			}
			job.BaselineReleaseID = f.baseline
			job.CandidateID, job.ReleaseID, err = classifyCandidate(cmd.Context(), svc, f.candidate)
			if err != nil {
				return friendlyReplay(err)
			}
			receipt, report, decision, err := svc.Replay(cmd.Context(), job)
			if err != nil {
				return friendlyReplay(err)
			}
			return writeReplay(cmd, f, receipt, report, decision)
		},
	}
	cmd.Flags().StringVar(&f.baseline, "baseline", "", "baseline release id")
	cmd.Flags().BoolVar(&f.empty, "empty-baseline", false, "compare against no knowledge, for a workspace with no release")
	cmd.Flags().StringVar(&f.candidate, "candidate", "", "candidate id or release id")
	fileFlag(cmd, &f.dataset, "dataset", "execution dataset (default execution_replay.dataset in the config)", "json")
	enumFlag(cmd, &f.runner, "runner", "fixture", "deterministic fixture runner, or a live model run (opt-in)", "fixture", "model")
	cmd.Flags().IntVar(&f.repetitions, "repetitions", 0, "paired repetitions, 1 to 10 (default 1 for fixture, 3 for model)")
	cmd.Flags().Float64Var(&f.threshold, "pass-threshold", 0, "pass rate a case needs over its repetitions (required for model)")
	cmd.Flags().StringVar(&f.seed, "seed-policy", "none", "none, per-trial or fixed:<n>; recorded, and unsupported by most providers")
	cmd.Flags().StringVar(&f.evaluationID, "evaluation-id", "", "idempotency key; repeat it to resume or to read the same result")
	reportFormatFlag(cmd, &f.format)
	fileFlag(cmd, &f.out, "out", "write the report to this file instead of standard output")
	cmd.Flags().BoolVar(&f.live, "live", false, "confirm a live model run")
	cmd.Flags().BoolVar(&f.heldOutOnly, "held-out-only", false, "advisory comparison using only cases marked held-out")
	cmd.Flags().IntVar(&f.maxModelCalls, "max-model-calls", 0, "required for a live held-out run; admit only if the worst-case call count fits")
	required(cmd, "candidate")
	cmd.MarkFlagsOneRequired("baseline", "empty-baseline")
	cmd.MarkFlagsMutuallyExclusive("baseline", "empty-baseline")
	return cmd
}

// selectReplayCases changes the dataset digest through the selected cases.
// A pilot receipt is therefore not interchangeable with the full release gate.
func selectReplayCases(ds replay.Dataset, heldOutOnly bool) (replay.Dataset, error) {
	if !heldOutOnly {
		return ds, nil
	}
	out := ds
	out.Cases = nil
	for _, c := range ds.Cases {
		if c.Split == replay.SplitHeldOut {
			out.Cases = append(out.Cases, c)
		}
	}
	if len(out.Cases) == 0 {
		return replay.Dataset{}, errors.New("--held-out-only: the dataset has no held-out cases")
	}
	return out, out.Validate()
}

func checkReplayBudget(f replayFlags, cases int) error {
	if f.runner != "model" {
		if f.maxModelCalls != 0 {
			return errors.New("--max-model-calls is only for --runner model")
		}
		return nil
	}
	if f.maxModelCalls < 0 || (f.heldOutOnly && f.maxModelCalls == 0) {
		return errors.New("a live held-out comparison needs a positive --max-model-calls")
	}
	if f.maxModelCalls > 0 {
		if f.repetitions < 2 || f.repetitions > replay.MaxRepetitions {
			return errors.New("a paid model budget needs --repetitions of 2 to 10")
		}
		// Each case runs twice per repetition (both arms). The durable store
		// permits MaxReservationsPerTrial reservations per trial: every turn,
		// twice, so a trial can be run again once on resume.
		worst := cases * f.repetitions * 2 * replay.MaxReservationsPerTrial
		if worst > f.maxModelCalls {
			return fmt.Errorf("live replay needs up to %d model calls; --max-model-calls is %d", worst, f.maxModelCalls)
		}
	}
	return nil
}

// classifyCandidate decides whether an id names a staged candidate or a
// release of this workspace.
func classifyCandidate(ctx context.Context, svc *publication.Service, id string) (candidate, release string, err error) {
	if _, _, err := svc.CandidateReader(ctx, id); err == nil {
		return id, "", nil
	} else if !errors.Is(err, publication.ErrReplayTarget) {
		return "", "", err
	}
	if _, err := svc.ReleaseRef(ctx, id); err != nil {
		return "", "", err
	}
	return "", id, nil
}

func writeReplay(cmd *cobra.Command, f replayFlags, receipt replay.Receipt, report replay.Report, decision replay.Decision) error {
	var body []byte
	if f.format == formatMarkdown {
		body = []byte(report.Markdown() + fmt.Sprintf("\nDecision: %s %v\nReceipt: `%s`\nCommand: `%s`\n", decision.Outcome, decision.Reasons, receipt.Digest, replayCommand(receipt, f)))
	} else {
		raw, err := replay.Canonical(struct {
			Receipt  replay.Receipt  `json:"receipt"`
			Decision replay.Decision `json:"decision"`
			Report   replay.Report   `json:"report"`
		}{receipt, decision, report})
		if err != nil {
			return err
		}
		body = append(raw, '\n')
	}
	return writeReport(cmd, f.out, body)
}

// replayCommand is the exact command that reproduces a deterministic run.
func replayCommand(receipt replay.Receipt, f replayFlags) string {
	baseline := "--baseline " + receipt.BaselineReleaseID
	if f.empty {
		baseline = "--empty-baseline"
	}
	command := fmt.Sprintf("kfactory eval replay %s --candidate %s --dataset <dataset> --runner %s --repetitions %d --evaluation-id %s",
		baseline, f.candidate, receipt.RunnerKind, receipt.Repetitions, receipt.EvaluationID)
	if f.heldOutOnly {
		command += " --held-out-only"
	}
	if f.live && f.runner == "model" {
		command += fmt.Sprintf(" --live --pass-threshold %g", f.threshold)
		if f.maxModelCalls > 0 {
			command += fmt.Sprintf(" --max-model-calls %d", f.maxModelCalls)
		}
	}
	return command
}

func newEvalLink(g *globals) *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use: "link", Args: cobra.NoArgs,
		Example: `  kfactory eval link --gap <gap-id> --case exec-dedupe-key --dataset cases.json
  kfactory eval link --gap <gap-id> --case id-eventid --retrieval`,
		Short: "Record the explicit link that lets an execution case prove a gap",
		Long: `Link binds one gap to one case of a dataset by the digest of the case
definition. Only a recorded link lets a gap be verified by execution proof, and
a link made after a comparison cannot prove it. Nothing is matched on text, and
a link is never changed or removed.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, svc, db, err := openReplay(cmd, g)
			if err != nil {
				return err
			}
			defer db.Close()
			if f.retrieval {
				return linkRetrieval(cmd, cfg, db, f)
			}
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
			created, err := svc.LinkGap(cmd.Context(), f.gap, ds, f.caseID, cfg.Operator.ActorID)
			if err != nil {
				return friendlyReplay(err)
			}
			return emit(cmd, f.format, map[string]any{"gap_id": f.gap, "case_id": f.caseID, "created": created}, nil)
		},
	}
	cmd.Flags().StringVar(&f.gap, "gap", "", "gap id")
	cmd.Flags().StringVar(&f.caseID, "case", "", "case id of the dataset")
	fileFlag(cmd, &f.dataset, "dataset", "execution dataset (default execution_replay.dataset in the config)", "json")
	cmd.Flags().BoolVar(&f.retrieval, "retrieval", false, "link a case of the configured retrieval benchmark (curation.retrieval_cases) instead of an execution case")
	formatFlag(cmd, &f.format)
	required(cmd, "gap", "case")
	return cmd
}

// linkRetrieval records the operator link between a gap and a case of the
// configured retrieval benchmark. The case must exist there, so a typo cannot
// create a link that no gate can ever evaluate.
func linkRetrieval(cmd *cobra.Command, cfg config.Config, db *postgres.DB, f replayFlags) error {
	if cfg.Curation.RetrievalCasesPath == "" {
		return errors.New("curation.retrieval_cases is not configured")
	}
	bench, err := evaluations.LoadBenchmark(cfg.Curation.RetrievalCasesPath)
	if err != nil {
		return fmt.Errorf("retrieval benchmark: %w", err)
	}
	known := false
	for _, c := range bench.Cases {
		known = known || c.ID == f.caseID
	}
	if !known {
		return fmt.Errorf("case %q is not in the retrieval benchmark", f.caseID)
	}
	created, err := gaps.NewService(db).LinkRetrievalCase(cmd.Context(), cfg.Workspace.ID, f.gap, f.caseID, cfg.Operator.ActorID)
	if errors.Is(err, gaps.ErrUnknownGap) {
		return errors.New("the gap was not found in this workspace")
	}
	if err != nil {
		return err
	}
	return emit(cmd, f.format, map[string]any{"gap_id": f.gap, "case_id": f.caseID, "retrieval": true, "created": created}, nil)
}

func newEvalShow(g *globals) *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use: "show <comparison-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory eval show <comparison-id>`,
		Short:   "Print the receipt and summary of a recorded comparison (metadata only)",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, svc, db, err := openReplay(cmd, g)
			if err != nil {
				return err
			}
			defer db.Close()
			view, err := svc.ReplayView(cmd.Context(), args[0])
			if err != nil {
				return friendlyReplay(err)
			}
			return emit(cmd, f.format, view, nil)
		},
	}
	formatFlag(cmd, &f.format)
	return cmd
}
