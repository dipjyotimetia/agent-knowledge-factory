package main

import (
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// newJobs lists the worker's scheduled batch jobs (ADR 0027): re-embedding,
// the curation drain, retention, learning discovery and source sync. It reads
// only.
func newJobs() *cobra.Command {
	var configPath, workspace string
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "List the worker's scheduled batch jobs and when each runs next",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			if err := domain.ValidateWorkspaceID(id); err != nil {
				return err
			}
			if cfg.DatabaseURL == "" {
				return errors.New("a database connection is not configured")
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return errors.New("the database is unavailable")
			}
			defer db.Close()
			list, err := jobs.Store{DB: db, Workspace: id}.List(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "JOB\tEVERY\tNEXT RUN (UTC)\tRUNNING\tLAST OUTCOME\tRUNS")
			for _, j := range list {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%v\t%s\t%d\n", j.Kind, j.Every, j.NextRunAt.UTC().Format(time.RFC3339), j.Running, j.LastOutcome, j.Runs)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	return cmd
}
