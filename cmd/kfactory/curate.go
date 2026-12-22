package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/spf13/cobra"
)

func newCurate(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "curate",
		Short: "Start or resume the investigation of a gap",
		Long: `An investigation turns pinned evidence into a proposed knowledge edit, which a
person reviews as a pull request. These commands queue the work; factory-worker
does it. Nothing here merges or publishes.`,
	}
	cmd.AddCommand(newCurateStart(g), newCurateResume(g))
	return cmd
}

// openCurate opens the investigation queue. The caller closes the database.
func openCurate(cmd *cobra.Command, g *globals) (config.Config, investigation.Store, *postgres.DB, error) {
	cfg, err := g.bound()
	if err != nil {
		return cfg, investigation.Store{}, nil, err
	}
	if cfg.DatabaseURL == "" {
		return cfg, investigation.Store{}, nil, errNoDatabase
	}
	if cfg.Switches.PauseIntake {
		return cfg, investigation.Store{}, nil, errors.New("investigation intake is paused (AKF_PAUSE_INTAKE)")
	}
	db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
	if err != nil {
		return cfg, investigation.Store{}, nil, err
	}
	store, err := runtime.InvestigationStore(cfg, db)
	if err != nil {
		db.Close()
		return cfg, investigation.Store{}, nil, err
	}
	return cfg, store, db, nil
}

func emitAttempt(cmd *cobra.Command, format, status, attemptID string) error {
	return emit(cmd, format, map[string]any{"status": status, "attempt_id": attemptID}, func(w io.Writer) error {
		_, err := fmt.Fprintln(w, status, attemptID)
		return err
	})
}

func newCurateStart(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "start <gap-id>",
		Short: "Queue an investigation of a gap, or return the one already queued",
		Long: `Queue an investigation of a gap and print its attempt id. When the gap already
has a live attempt, that attempt is returned. When the gap is blocked by an
attempt whose pull request could not be opened, that step is retried
("retrying-pr").`,
		Example: "  kfactory curate start 0b9d6c1e-6f0f-4b54-9d0a-3f1f6f0c2a11",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, store, db, err := openCurate(cmd, g)
			if err != nil {
				return err
			}
			defer db.Close()
			ctx := cmd.Context()
			attempt, err := store.Enqueue(ctx, args[0])
			if errors.Is(err, investigation.ErrTerminal) {
				// A gap blocked by a pending pull request reopens that attempt's
				// open step, which adopts the PR on its deterministic branch or
				// opens it. Any other terminal gap keeps the original error.
				retried, retryErr := store.RetryPendingPR(ctx, args[0])
				if errors.Is(retryErr, investigation.ErrMismatch) {
					return err
				}
				if retryErr != nil {
					return retryErr
				}
				return emitAttempt(cmd, format, "retrying-pr", retried.AttemptID)
			}
			if err != nil {
				return err
			}
			return emitAttempt(cmd, format, "pending", attempt.AttemptID)
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

func newCurateResume(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:     "resume <attempt-id>",
		Short:   "Resume a parked investigation attempt",
		Long:    "Resume an attempt that is parked waiting for a person. It needs a reachable Temporal server.",
		Example: "  kfactory curate resume 5c3b7a52-2a55-4b2e-8a43-0d3f0a7a9b10",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, store, db, err := openCurate(cmd, g)
			if err != nil {
				return err
			}
			defer db.Close()
			ctx := cmd.Context()
			temporalClient, err := workflows.Dial(workflows.TemporalFromConfig(cfg.Temporal))
			if err != nil {
				return err
			}
			defer temporalClient.Close()
			attempt, err := store.Resume(ctx, args[0])
			if err != nil {
				return err
			}
			if err = temporalClient.SignalWorkflow(ctx, investigation.WorkflowID(attempt), "", workflows.SignalResume, true); err != nil {
				return err
			}
			return emitAttempt(cmd, format, "resumed", attempt.AttemptID)
		},
	}
	formatFlag(cmd, &format)
	return cmd
}
