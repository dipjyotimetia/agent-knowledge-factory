package main

import (
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

func newRetain() *cobra.Command {
	var configPath, workspace string
	cmd := &cobra.Command{
		Use:   "retain",
		Short: "Delete operational rows older than the workspace retention window",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			svc, _, err := openIndex(ctx, configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			svc.DB.Retention = runtime.RetentionPolicy(cfg.Retention)
			if err := svc.DB.EnforceRetention(ctx, id, postgres.RetentionOptions{}); err != nil {
				return fmt.Errorf("enforce retention: %w", err)
			}
			hold, err := svc.DB.GetLegalHold(ctx, id)
			switch {
			case errors.Is(err, postgres.ErrNotFound), errors.Is(err, pgx.ErrNoRows):
				// No workspace row means no hold to report.
			case err != nil:
				return fmt.Errorf("read legal hold: %w", err)
			case hold.Active:
				fmt.Fprintln(cmd.OutOrStdout(), "retention suspended: the workspace is under a legal hold")
				return nil
			}
			fmt.Fprintln(cmd.OutOrStdout(), "retention applied")
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	return cmd
}

func newExport() *cobra.Command {
	var configPath, workspace string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Write gap metadata to stdout. Snapshot bodies are omitted.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			svc, _, err := openIndex(cmd.Context(), configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			raw, err := svc.DB.Export(cmd.Context(), id)
			if err != nil {
				return fmt.Errorf("export: %w", err)
			}
			_, err = cmd.OutOrStdout().Write(raw)
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	return cmd
}
