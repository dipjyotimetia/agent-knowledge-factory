package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/harvest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

// newEvalHarvest writes candidate retrieval benchmark cases from the
// workspace's query log and the items agents reported using. The file is a
// draft for review: nothing is added to a gate.
func newEvalHarvest() *cobra.Command {
	var configPath, workspace, out string
	var since, window time.Duration
	var limit, heldOutEvery, minSupport int
	cmd := &cobra.Command{
		Use:   "harvest",
		Short: "Write candidate benchmark cases from the query log and observed use",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if out == "" {
				return errors.New("--out is required")
			}
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			if err := domain.ValidateWorkspaceID(id); err != nil {
				return err
			}
			if cfg.DatabaseURL == "" {
				return errors.New("set AKF_DATABASE_URL")
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			now := time.Now().UTC()
			f, err := harvest.Harvest(cmd.Context(), db, id, harvest.Options{
				Since: now.Add(-since), Until: now, Window: window, Limit: limit, HeldOutEvery: heldOutEvery, MinSupport: minSupport})
			if err != nil {
				return err
			}
			raw, err := json.MarshalIndent(f, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(out, append(raw, '\n'), 0o600); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "read=%d cases=%d unlabelled=%d withheld=%d unsupported=%d\n",
				f.Read, len(f.Cases), len(f.Unlabelled), f.Withheld, f.Unsupported)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&out, "out", "", "file to write the candidate cases to")
	cmd.Flags().DurationVar(&since, "since", 30*24*time.Hour, "how far back to read the query log")
	cmd.Flags().DurationVar(&window, "window", harvest.DefaultWindow, "how long after a query a reported use labels it")
	cmd.Flags().IntVar(&limit, "limit", harvest.DefaultLimit, "query log rows to read")
	cmd.Flags().IntVar(&heldOutEvery, "held-out-every", harvest.DefaultHeldOutEvery, "one case in N goes to the held-out split")
	cmd.Flags().IntVar(&minSupport, "min-support", 1, "distinct actors whose use must label a query")
	return cmd
}
