package main

import (
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// newJobs lists the worker's scheduled batch jobs (ADR 0027): re-embedding,
// the curation drain, retention, learning discovery and source sync. It reads
// only.
func newJobs(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "Inspect the worker's scheduled batch jobs",
	}
	cmd.AddCommand(newJobsList(g))
	return cmd
}

type jobView struct {
	Job         string    `json:"job"`
	Every       string    `json:"every"`
	NextRunAt   time.Time `json:"next_run_at"`
	Running     bool      `json:"running"`
	LastOutcome string    `json:"last_outcome"`
	Runs        int64     `json:"runs"`
}

func newJobsList(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:     "list",
		Short:   "List the batch jobs, how often each runs and when it runs next",
		Example: "  kfactory jobs list",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			if err := domain.ValidateWorkspaceID(id); err != nil {
				return err
			}
			if cfg.DatabaseURL == "" {
				return errNoDatabase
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
			views := make([]jobView, len(list))
			for i, j := range list {
				views[i] = jobView{j.Kind, j.Every.String(), j.NextRunAt.UTC(), j.Running, j.LastOutcome, j.Runs}
			}
			return emit(cmd, format, map[string]any{"jobs": views}, func(w io.Writer) error {
				rows := make([][]string, len(views))
				for i, v := range views {
					rows[i] = []string{v.Job, v.Every, v.NextRunAt.Format(time.RFC3339), strconv.FormatBool(v.Running), v.LastOutcome, strconv.FormatInt(v.Runs, 10)}
				}
				return printTable(w, []string{"JOB", "EVERY", "NEXT RUN (UTC)", "RUNNING", "LAST OUTCOME", "RUNS"}, rows)
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}
