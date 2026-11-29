package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/spf13/cobra"
)

func newExperience() *cobra.Command {
	cmd := &cobra.Command{Use: "experience", Short: "Import and inspect experience events"}
	cmd.AddCommand(newExperienceImport(), newExperienceStats())
	return cmd
}

func newExperienceImport() *cobra.Command {
	var configPath, path, format, runID string
	cmd := &cobra.Command{
		Use: "import", Args: cobra.NoArgs,
		Short: "Import a local file of experience events (operator, audited)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, workspace, err := loadOps(configPath, "")
			if err != nil {
				return err
			}
			if err := domain.ValidateWorkspaceID(workspace); err != nil {
				return err
			}
			if cfg.Traces.OperatorActorID == "" || cfg.DatabaseURL == "" {
				return errors.New("experience import requires a configured operator and application database")
			}
			raw, err := traces.ReadLocal(path)
			if err != nil {
				return err
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			svc := experience.NewService(db, cfg.Experience)
			if !svc.Enabled() {
				return experience.ErrDisabled
			}
			events, source, err := loadExperience(raw, format, runID, svc)
			if err != nil {
				return err
			}
			result, err := svc.Import(cmd.Context(), experience.Import{
				WorkspaceID: workspace, OperatorActor: cfg.Traces.OperatorActorID, Source: source,
				Owners: cfg.Traces.RunOwners, Events: events,
			})
			if err != nil {
				return err
			}
			accepted, duplicate, rejected := result.Counts()
			reasons := map[string]int{}
			for _, receipt := range result.Receipts {
				if receipt.Reason != "" {
					reasons[receipt.Reason]++
				}
			}
			out, err := json.Marshal(map[string]any{"accepted": accepted, "duplicate": duplicate, "rejected": rejected, "reasons": reasons})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&path, "file", "", "local input file")
	cmd.Flags().StringVar(&format, "format", "native", "native, otel-json or trace-json")
	cmd.Flags().StringVar(&runID, "run-id", "", "run id (trace-json only)")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

// loadExperience adapts a file to raw native events. Adapter reports print
// counts only.
func loadExperience(raw []byte, format, runID string, svc *experience.Service) ([]json.RawMessage, experience.Source, error) {
	switch format {
	case "native":
		batch, err := experience.DecodeBatch(raw, experience.Limits{MaxBatchBytes: traces.MaxBytes, MaxEventsPerBatch: 100000})
		return batch.Events, experience.SourceNative, err
	case "otel-json":
		envelopes, _, err := experience.FromOTelJSON(raw)
		if err != nil {
			return nil, "", err
		}
		events, err := experience.EncodeEnvelopes(envelopes)
		return events, experience.SourceOTelJSON, err
	case "trace-json":
		doc, err := traces.ImportJSON(raw)
		if err != nil {
			return nil, "", err
		}
		events, err := experience.EncodeEnvelopes(experience.FromTranscript(runID, doc, svc.Now()))
		return events, experience.SourceTraceJSON, err
	default:
		return nil, "", fmt.Errorf("unknown format %q", format)
	}
}

func newExperienceStats() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use: "stats", Args: cobra.NoArgs,
		Short: "Print experience counters for the workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, workspace, err := loadOps(configPath, "")
			if err != nil {
				return err
			}
			if err := domain.ValidateWorkspaceID(workspace); err != nil {
				return err
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			stats, err := (experience.Store{DB: db}).Stats(cmd.Context(), workspace, time.Now())
			if err != nil {
				return err
			}
			out, err := json.Marshal(stats)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "trusted workspace config file")
	return cmd
}
