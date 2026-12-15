package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/spf13/cobra"
)

func newCurate() *cobra.Command {
	var configPath, workspace, gapID, resumeID string
	cmd := &cobra.Command{
		Use:   "curate",
		Short: "Queue or resume an investigation attempt",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			if id != cfg.Workspace.ID {
				return investigation.ErrMismatch
			}
			if cfg.DatabaseURL == "" {
				return errors.New("AKF_DATABASE_URL is required to queue investigations")
			}
			if cfg.Switches.PauseIntake {
				return errors.New("investigation intake is paused")
			}
			ctx := cmd.Context()
			db, err := postgres.Open(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			store, err := runtime.InvestigationStore(cfg, db)
			if err != nil {
				return err
			}
			if resumeID != "" {
				temporalClient, err := workflows.Dial(workflows.TemporalFromConfig(cfg.Temporal))
				if err != nil {
					return err
				}
				defer temporalClient.Close()
				attempt, err := store.Resume(ctx, resumeID)
				if err != nil {
					return err
				}
				if err = temporalClient.SignalWorkflow(ctx, investigation.WorkflowID(attempt), "", workflows.SignalResume, true); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "resumed", attempt.AttemptID)
				return nil
			}
			if gapID == "" {
				return errors.New("gap id is required")
			}
			attempt, err := store.Enqueue(ctx, gapID)
			if errors.Is(err, investigation.ErrTerminal) {
				// A gap blocked by a pending pull request reopens that attempt's
				// open step, which adopts the PR on its deterministic branch or
				// opens it. Any other terminal gap keeps the original error.
				retried, retryErr := store.RetryPendingPR(ctx, gapID)
				if errors.Is(retryErr, investigation.ErrMismatch) {
					return err
				}
				if retryErr != nil {
					return retryErr
				}
				fmt.Fprintln(cmd.OutOrStdout(), "retrying-pr", retried.AttemptID)
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "pending", attempt.AttemptID)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&gapID, "gap", "", "canonical gap id")
	cmd.Flags().StringVar(&resumeID, "resume", "", "parked attempt id")
	cmd.MarkFlagsMutuallyExclusive("gap", "resume")
	return cmd
}

func newEval() *cobra.Command {
	var configPath, workspace, cases string
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Score the golden case file against the published index",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			if cases == "" {
				cases = cfg.Curation.CasesPath
			}
			loaded, err := evaluations.Load(cases)
			if err != nil {
				return err
			}
			svc, _, err := openIndex(cmd.Context(), configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			report, err := evaluations.RunRetrieval(cmd.Context(), loaded, func(ctx context.Context, query string) ([]evaluations.Hit, error) {
				hits, err := svc.Search(ctx, id, query, "", 3)
				if err != nil {
					return nil, err
				}
				var out []evaluations.Hit
				for _, hit := range hits {
					item, err := svc.Get(ctx, id, hit.URI, "")
					if err != nil {
						return nil, err
					}
					out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
				}
				return out, nil
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "passed=%d failed=%d critical_failures=%d\n", report.Passed, report.Failed, report.CriticalFailures)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&cases, "cases", "", "case file")
	cmd.AddCommand(newEvalReplay(), newEvalLink(), newEvalShow(), newEvalHarvest())
	return cmd
}

func loadOps(configPath, workspace string) (config.Config, string, error) {
	if configPath == "" {
		configPath = os.Getenv("AKF_CONFIG")
	}
	cfg, err := runtime.LoadConfig(configPath, os.Getenv)
	if err != nil {
		return config.Config{}, "", fmt.Errorf("load config: %w", err)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
		return config.Config{}, "", fmt.Errorf("audit key: %w", err)
	}
	id := workspace
	if id == "" {
		id = cfg.Workspace.ID
	}
	return cfg, id, nil
}
