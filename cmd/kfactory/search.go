package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

func newSearch() *cobra.Command {
	var configPath, workspace, itemType, revision string
	var limit int
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Search the published knowledge index",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, id, err := openIndex(cmd.Context(), configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			hits, err := svc.Published().SearchRevision(cmd.Context(), id, args[0], itemType, limit, revision)
			if err != nil {
				return err
			}
			for _, hit := range hits {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", hit.URI, hit.Revision, hit.Title)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&revision, "revision", "", "active Git SHA")
	cmd.Flags().StringVar(&itemType, "type", "", "concept or skill")
	cmd.Flags().IntVar(&limit, "limit", 10, "maximum results")
	return cmd
}

func newIndexCmd() *cobra.Command {
	var configPath, workspace, sha string
	var bootstrap bool
	cmd := &cobra.Command{
		Use: "index", Short: "Queue validation of the authoritative Git tree",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			if id != cfg.Workspace.ID {
				return publication.ErrIdentity
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			svc, _, err := retrieval.NewIndex(db, os.Getenv)
			if err != nil {
				return err
			}
			releases, err := runtime.NewPublication(cfg, db, svc, os.Getenv)
			if err != nil {
				return err
			}
			trigger := "operator"
			if bootstrap {
				trigger = "bootstrap"
			}
			op, err := releases.RequestRelease(cmd.Context(), publication.Request{Trigger: trigger, ObservedSHA: sha})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "pending %s\n", op)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&sha, "sha", "", "observed Git SHA")
	cmd.Flags().BoolVar(&bootstrap, "bootstrap", false, "queue held bootstrap")
	return cmd
}

func openIndex(ctx context.Context, configPath, workspace string) (*index.Service, string, error) {
	if configPath == "" {
		configPath = os.Getenv("AKF_CONFIG")
	}
	cfg, err := config.Load(configPath, os.Getenv)
	if err != nil {
		return nil, "", fmt.Errorf("load config: %w", err)
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
		return nil, "", fmt.Errorf("audit key: %w", err)
	}
	id := workspace
	if id == "" {
		id = cfg.Workspace.ID
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return nil, "", err
	}
	dsn := cfg.DatabaseURL
	if dsn == "" {
		dsn = cfg.InstallerDatabaseURL
	}
	if dsn == "" {
		return nil, "", errors.New("set AKF_DATABASE_URL")
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return nil, "", fmt.Errorf("open database: %w", err)
	}
	svc, _, err := retrieval.NewIndex(db, os.Getenv)
	if err != nil {
		db.Close()
		return nil, "", fmt.Errorf("search configuration: %w", err)
	}
	return svc, id, nil
}
