package main

import (
	"context"
	"fmt"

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
			svc, _, err := openIndex(configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			svc.DB.Retention = cfg.Retention.Policy()
			if err := svc.DB.EnforceRetention(context.Background(), id); err != nil {
				return err
			}
			if hold, err := svc.DB.GetLegalHold(context.Background(), id); err == nil && hold.Active {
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
			svc, _, err := openIndex(configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			raw, err := svc.DB.Export(context.Background(), id)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(raw)
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	return cmd
}
