package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/spf13/cobra"
)

func newTraces(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "traces", Short: "Import sanitized agent traces"}
	var path, runID, format string
	importCmd := &cobra.Command{
		Use: "import", Args: cobra.NoArgs,
		Example: `  kfactory traces import --file trace.json --run-id run-demo`,
		Short:   "Import one local trace file for a configured run and print its reference",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.bound()
			if err != nil {
				return err
			}
			owner := cfg.Traces.RunOwners[runID]
			if owner == "" || cfg.Traces.OperatorActorID == "" || cfg.DatabaseURL == "" {
				return errors.New("trace import requires a configured operator, run owner and application database")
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
			operator := auth.Principal{WorkspaceID: cfg.Workspace.ID, ActorID: cfg.Traces.OperatorActorID, Role: auth.RoleCurator}
			ref, err := (traces.Store{DB: db}).Import(cmd.Context(), operator, runID, owner, raw)
			if err != nil {
				return err
			}
			return emit(cmd, format, map[string]any{"trace_ref": ref}, func(w io.Writer) error {
				_, err := fmt.Fprintln(w, ref)
				return err
			})
		},
	}
	fileFlag(importCmd, &path, "file", "local trace JSON file", "json")
	formatFlag(importCmd, &format)
	importCmd.Flags().StringVar(&runID, "run-id", "", "configured run id")
	required(importCmd, "file", "run-id")
	cmd.AddCommand(importCmd)
	return cmd
}
