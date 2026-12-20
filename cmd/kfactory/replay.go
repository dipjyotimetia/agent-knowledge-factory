package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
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
	configPath, workspace, baseline, candidate, dataset, runner string
	seed, evaluationID, format, out                             string
	repetitions, maxModelCalls                                  int
	threshold                                                   float64
	live, empty, retrieval, heldOutOnly                         bool
	gap, caseID                                                 string
}

func (f *replayFlags) common(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "must match workspace.workspace_id in the config")
}

// open connects as the configured operator. Replay is a trusted operator and
// worker capability: it reads private candidates and pinned releases, which no
// agent token, HTTP route or MCP tool can.
func (f *replayFlags) open(cmd *cobra.Command) (config.Config, *publication.Service, *postgres.DB, error) {
	cfg, id, err := loadOps(f.configPath, f.workspace)
	if err != nil {
		return cfg, nil, nil, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return cfg, nil, nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return cfg, nil, nil, err
	}
	if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
		return cfg, nil, nil, errors.New("replay is an operator action: it needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
	}
	db, err := postgres.Open(cmd.Context(), cfg.Operator.DatabaseURL)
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

func newEvalReplay() *cobra.Command {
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
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, svc, db, err := f.open(cmd)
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
			switch f.runner {
			case "", "fixture":
			case "model":
				if !f.live {
					return errors.New("--runner model is a live run: pass --live to confirm it")
				}
				if f.repetitions < 2 || f.threshold <= 0 {
					return errors.New("a live run needs --repetitions of 2 to 10 and an explicit --pass-threshold")
				}
				runner, err := runtime.ModelRunner(cfg, os.Getenv)
				if err != nil {
					return err
				}
				job.Runner = runner
			default:
				return fmt.Errorf("--runner %q is not fixture or model", f.runner)
			}
			if !f.empty {
				if f.baseline == "" {
					return errors.New("name the baseline release with --baseline, or --empty-baseline")
				}
				job.BaselineReleaseID = f.baseline
			}
			if f.candidate == "" {
				return errors.New("name the candidate with --candidate (a candidate id or a release id)")
			}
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
	f.common(cmd)
	cmd.Flags().StringVar(&f.baseline, "baseline", "", "baseline release id")
	cmd.Flags().BoolVar(&f.empty, "empty-baseline", false, "compare against no knowledge, for a workspace with no release")
	cmd.Flags().StringVar(&f.candidate, "candidate", "", "candidate id or release id")
	cmd.Flags().StringVar(&f.dataset, "dataset", "", "execution dataset (default execution_replay.dataset)")
	cmd.Flags().StringVar(&f.runner, "runner", "fixture", "fixture (deterministic) or model (live, opt-in)")
	cmd.Flags().IntVar(&f.repetitions, "repetitions", 0, "paired repetitions, 1 to 10 (default 1 for fixture, 3 for model)")
	cmd.Flags().Float64Var(&f.threshold, "pass-threshold", 0, "pass rate a case needs over its repetitions (required for model)")
	cmd.Flags().StringVar(&f.seed, "seed-policy", "none", "none, per-trial or fixed:<n>; recorded, and unsupported by most providers")
	cmd.Flags().StringVar(&f.evaluationID, "evaluation-id", "", "idempotency key; repeat it to resume or to read the same result")
	cmd.Flags().StringVar(&f.format, "format", "json", "json or markdown")
	cmd.Flags().StringVar(&f.out, "out", "", "write the report to this file instead of standard output")
	cmd.Flags().BoolVar(&f.live, "live", false, "confirm a live model run")
	cmd.Flags().BoolVar(&f.heldOutOnly, "held-out-only", false, "advisory comparison using only cases marked held-out")
	cmd.Flags().IntVar(&f.maxModelCalls, "max-model-calls", 0, "required for a live held-out run; admit only if the worst-case call count fits")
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
	switch f.format {
	case "markdown":
		body = []byte(report.Markdown() + fmt.Sprintf("\nDecision: %s %v\nReceipt: `%s`\nCommand: `%s`\n", decision.Outcome, decision.Reasons, receipt.Digest, replayCommand(receipt, f)))
	case "json", "":
		raw, err := replay.Canonical(struct {
			Receipt  replay.Receipt  `json:"receipt"`
			Decision replay.Decision `json:"decision"`
			Report   replay.Report   `json:"report"`
		}{receipt, decision, report})
		if err != nil {
			return err
		}
		body = append(raw, '\n')
	default:
		return fmt.Errorf("--format %q is not json or markdown", f.format)
	}
	if f.out != "" {
		return os.WriteFile(f.out, body, 0o600)
	}
	_, err := cmd.OutOrStdout().Write(body)
	return err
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

func newEvalLink() *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use: "link", Args: cobra.NoArgs,
		Short: "Record the explicit link that lets an execution case prove a gap",
		Long: `Link binds one gap to one case of a dataset by the digest of the case
definition. Only a recorded link lets a gap be verified by execution proof, and
a link made after a comparison cannot prove it. Nothing is matched on text, and
a link is never changed or removed.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, svc, db, err := f.open(cmd)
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
			ds, err := replay.LoadDataset(dataset)
			if err != nil {
				return fmt.Errorf("dataset: %w", err)
			}
			created, err := svc.LinkGap(cmd.Context(), f.gap, ds, f.caseID, cfg.Operator.ActorID)
			if err != nil {
				return friendlyReplay(err)
			}
			return printJSON(cmd.OutOrStdout(), map[string]any{"gap_id": f.gap, "case_id": f.caseID, "created": created})
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.gap, "gap", "", "gap id")
	cmd.Flags().StringVar(&f.caseID, "case", "", "case id of the dataset")
	cmd.Flags().StringVar(&f.dataset, "dataset", "", "execution dataset (default execution_replay.dataset)")
	cmd.Flags().BoolVar(&f.retrieval, "retrieval", false, "link a case of the configured retrieval benchmark (curation.retrieval_cases) instead of an execution case")
	_ = cmd.MarkFlagRequired("gap")
	_ = cmd.MarkFlagRequired("case")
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
	return printJSON(cmd.OutOrStdout(), map[string]any{"gap_id": f.gap, "case_id": f.caseID, "retrieval": true, "created": created})
}

func newEvalShow() *cobra.Command {
	var f replayFlags
	cmd := &cobra.Command{
		Use: "show COMPARISON_ID", Args: cobra.ExactArgs(1),
		Short: "Print the receipt and summary of a recorded comparison (metadata only)",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, svc, db, err := f.open(cmd)
			if err != nil {
				return err
			}
			defer db.Close()
			view, err := svc.ReplayView(cmd.Context(), args[0])
			if err != nil {
				return friendlyReplay(err)
			}
			return printJSON(cmd.OutOrStdout(), view)
		},
	}
	f.common(cmd)
	return cmd
}
