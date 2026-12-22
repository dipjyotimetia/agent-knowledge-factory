package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/spf13/cobra"
)

func newExperience(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "experience", Short: "Import and inspect experience events"}
	cmd.AddCommand(newExperienceImport(g), newExperienceStats(g))
	return cmd
}

func newExperienceImport(g *globals) *cobra.Command {
	var path, inputFormat, format string
	cmd := &cobra.Command{
		Use: "import", Args: cobra.NoArgs,
		Example: `  kfactory experience import --file events.json
  kfactory experience import --file spans.json --input-format otel-json`,
		Short: "Import a local file of experience events (operator, audited)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.bound()
			if err != nil {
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
			events, source, err := loadExperience(raw, inputFormat)
			if err != nil {
				return err
			}
			result, err := svc.Import(cmd.Context(), experience.Import{
				WorkspaceID: cfg.Workspace.ID, OperatorActor: cfg.Traces.OperatorActorID, Source: source,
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
			return emit(cmd, format, map[string]any{"accepted": accepted, "duplicate": duplicate, "rejected": rejected, "reasons": reasons}, nil)
		},
	}
	fileFlag(cmd, &path, "file", "local input file", "json", "jsonl")
	enumFlag(cmd, &inputFormat, "input-format", "native", "format of the input file", "native", "otel-json")
	formatFlag(cmd, &format)
	required(cmd, "file")
	return cmd
}

// loadExperience adapts a file to raw native events. Adapter reports print
// counts only.
func loadExperience(raw []byte, format string) ([]json.RawMessage, experience.Source, error) {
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
	default:
		return nil, "", fmt.Errorf("unknown format %q", format)
	}
}

func newExperienceStats(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use: "stats", Args: cobra.NoArgs,
		Example: `  kfactory experience stats`,
		Short:   "Print experience counters for the workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, db, err := g.app(cmd)
			if err != nil {
				return err
			}
			defer db.Close()
			stats, err := (experience.Store{DB: db}).Stats(cmd.Context(), cfg.Workspace.ID, time.Now())
			if err != nil {
				return err
			}
			return emit(cmd, format, stats, nil)
		},
	}
	formatFlag(cmd, &format)
	return cmd
}
