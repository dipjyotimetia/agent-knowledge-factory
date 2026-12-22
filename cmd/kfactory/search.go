package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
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

// newExplain traces one query against the active release and reports the
// first ranking stage that lost the target item, or its rank. It is an
// operator diagnostic: it prints the ranker's raw features, which no agent
// surface returns, and records nothing in the query log.
func newExplain() *cobra.Command {
	var configPath, workspace, target, itemType, domainName, task string
	var limit int
	cmd := &cobra.Command{
		Use:   "explain [query]",
		Short: "Explain why a knowledge item does or does not come back for a query",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if configPath == "" {
				configPath = os.Getenv("AKF_CONFIG")
			}
			cfg, err := runtime.LoadConfig(configPath, os.Getenv)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			svc, id, err := openIndex(cmd.Context(), configPath, workspace)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			ranking, err := retrieval.FromEnv(os.Getenv)
			if err != nil {
				return fmt.Errorf("search configuration: %w", err)
			}
			engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
			if err != nil {
				return fmt.Errorf("embeddings: %w", err)
			}
			x, err := engine.Explain(cmd.Context(), retrieval.PublishedSource(svc, id), retrieval.ExplainRequest{
				Query: args[0], Target: target, Type: itemType, Domain: domainName, TaskKind: task, Limit: limit})
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(x)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&target, "target", "", "kb:// URI of the item expected in the results")
	cmd.Flags().StringVar(&itemType, "type", "", "concept, skill or data-access")
	cmd.Flags().StringVar(&domainName, "domain", "", "knowledge domain")
	cmd.Flags().StringVar(&task, "task-kind", "", "answer, procedure or data-access")
	cmd.Flags().IntVar(&limit, "limit", retrieval.DefaultLimit, "result limit the query is judged against")
	_ = cmd.MarkFlagRequired("target")
	return cmd
}

func newIndexCmd() *cobra.Command {
	var configPath, workspace, sha string
	var bootstrap, run bool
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
			svc, _, err := runtime.NewIndex(cfg, db, os.Getenv)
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
			if !run {
				return nil
			}
			if err := syncForRun(cmd, runtime.NewSyncer(cfg, db, os.Getenv)); err != nil {
				return err
			}
			return processReleases(cmd, releases)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&sha, "sha", "", "observed Git SHA")
	cmd.Flags().BoolVar(&bootstrap, "bootstrap", false, "queue held bootstrap")
	cmd.Flags().BoolVar(&run, "run", false, "run the queued validation here instead of waiting for factory-worker (local mode)")
	return cmd
}

// syncForRun stores the current version of every configured source, which the
// release gate reads. factory-worker does this on a schedule. It ignores the
// poll interval, because a source pinned again a minute ago is what the next
// run is about. A source that cannot be read is named and does not stop the
// run: the gate decides on what is stored.
func syncForRun(cmd *cobra.Command, syncer *sources.Syncer) error {
	results, err := syncer.SyncAll(cmd.Context(), "operator", true)
	if err != nil {
		return friendlySources(err)
	}
	for _, r := range results {
		if r.Outcome != sources.OutcomeComplete {
			fmt.Fprintf(cmd.OutOrStdout(), "source %s %s: %s\n", r.SourceID, r.Outcome, r.Code)
		}
	}
	return nil
}

// processReleases runs queued publication operations in this process until
// none is left. It is what factory-worker does, for local mode, which runs
// no worker (ADR 0027). The release gate and the hold apply unchanged: a held
// workspace stops at a validated candidate, and the operator resumes it.
func processReleases(cmd *cobra.Command, releases *publication.Service) error {
	out := cmd.OutOrStdout()
	for range 20 {
		did, err := releases.Process(cmd.Context())
		if errors.Is(err, publication.ErrHeld) {
			fmt.Fprintln(out, "validated; the workspace is held. Publish with kfactory publication resume, then kfactory index --run")
			continue
		}
		if err != nil {
			return err
		}
		if !did {
			break
		}
	}
	st, err := releases.Status(cmd.Context())
	if err != nil {
		return err
	}
	for _, w := range st.Withheld {
		fmt.Fprintf(out, "left out %q: %s\n", w.Path, w.Reason)
	}
	published := st.ActiveSHA
	if published == "" {
		published = "nothing yet"
	}
	fmt.Fprintf(out, "mode %s, generation %d, published %s\n", st.Mode, st.Generation, published)
	return nil
}

func openIndex(ctx context.Context, configPath, workspace string) (*index.Service, string, error) {
	if configPath == "" {
		configPath = os.Getenv("AKF_CONFIG")
	}
	cfg, err := runtime.LoadConfig(configPath, os.Getenv)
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
	svc, _, err := runtime.NewIndex(cfg, db, os.Getenv)
	if err != nil {
		db.Close()
		return nil, "", fmt.Errorf("search configuration: %w", err)
	}
	return svc, id, nil
}
