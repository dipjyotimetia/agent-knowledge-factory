package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/spf13/cobra"
)

func newServe() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the HTTP control API",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if configPath == "" {
				configPath = os.Getenv("AKF_CONFIG")
			}
			cfg, err := config.Load(configPath, os.Getenv)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			stopOTEL, err := otelx.Start(ctx, "kfactory")
			if err != nil {
				return err
			}
			defer func() { _ = stopOTEL(context.Background()) }()
			db, err := postgres.Open(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			authn, err := auth.New(cfg.Tokens)
			if err != nil {
				return err
			}
			srv := api.New(nil, db, db, authn)
			srv.BoundWorkspace = cfg.Workspace.ID
			knowledge, ranking, err := retrieval.NewIndex(db, os.Getenv)
			if err != nil {
				return err
			}
			engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
			if err != nil {
				return err
			}
			srv.SetKnowledge(knowledge.Published())
			srv.SetRetrieval(retrieval.NewPublic(knowledge, engine))
			srv.GapIntake = gaps.NewService(db)
			srv.Gaps = srv.GapIntake
			if cfg.Workspace.ID != "" && os.Getenv("AKF_PAUSE_INTAKE") != "1" {
				starter := workflows.AttemptStarter{Store: runtime.NewInvestigationStore(cfg, db)}
				srv.StartGap = starter.StartInvestigation
			}
			srv.DB = db
			srv.Experience = experience.NewService(db, cfg.Experience)
			srv.WebhookSecret = os.Getenv("GITHUB_WEBHOOK_SECRET")
			srv.ReviewWorkspace = cfg.Workspace.ID
			srv.SourceEvents = &sources.WebhookIngest{DB: db, Lookup: os.Getenv}
			if cfg.Workspace.ID != "" {
				srv.Publication, _ = runtime.NewPublication(cfg, db, knowledge, os.Getenv)
			}
			temporalCfg := workflows.TemporalFromLookup(os.Getenv)
			if temporalCfg.Address != "" {
				temporalClient, err := workflows.Dial(temporalCfg)
				if err != nil {
					return err
				}
				defer temporalClient.Close()
				srv.Reviews = runtime.NewReviews(temporalClient, cfg, db, knowledge, os.Getenv)
			}
			httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: otelx.Middleware(srv.Handler()), ReadHeaderTimeout: 5 * time.Second}
			go func() {
				<-ctx.Done()
				shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpServer.Shutdown(shutdown)
			}()
			fmt.Fprintf(cmd.OutOrStdout(), "listening %s\n", cfg.HTTPAddr)
			if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	return cmd
}

func newRetain() *cobra.Command {
	var configPath, workspace string
	cmd := &cobra.Command{
		Use:   "retain",
		Short: "Delete operational rows older than the workspace retention window",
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
			if err := svc.DB.EnforceRetention(context.Background(), id); err != nil {
				return err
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
