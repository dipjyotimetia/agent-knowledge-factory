package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance/probe"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

// newKnowledgeProbe runs the advisory contradiction probe over the active
// release. It needs the curator model opt-in, because it sends section text
// to the model, and it prints a report for the owner. It changes nothing
// but the verdict cache.
func newKnowledgeProbe() *cobra.Command {
	var configPath, workspace, queriesPath, out string
	var fromLog time.Duration
	var maxQueries, maxPairs, budget int
	var floor float64
	cmd := &cobra.Command{
		Use:   "probe-contradictions",
		Short: "Ask the model whether sections retrieval serves together contradict each other (advisory)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if (queriesPath == "") == (fromLog == 0) {
				return errors.New("give exactly one of --queries or --from-log")
			}
			cfg, id, err := loadOps(configPath, workspace)
			if err != nil {
				return err
			}
			mc := cfg.Curation.Model
			if mc == nil || !mc.Enabled || !mc.AllowDataTransfer {
				return errors.New("the probe sends section text to the model: it needs curation.model.enabled and curation.model.allow_data_transfer")
			}
			key, err := mc.ModelAPIKey(os.Getenv)
			if err != nil {
				return fmt.Errorf("model API key: %w", err)
			}
			if cfg.DatabaseURL == "" {
				return errors.New("set AKF_DATABASE_URL")
			}
			db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer db.Close()
			svc, ranking, err := runtime.NewIndex(cfg, db, os.Getenv)
			if err != nil {
				return err
			}
			engine, err := embeddings.Build(cfg.Embeddings, ranking, os.Getenv)
			if err != nil {
				return err
			}
			var queries []string
			if queriesPath != "" {
				queries, err = readQueries(queriesPath, maxQueries)
			} else {
				queries, err = recentQueries(cmd.Context(), db, id, time.Now().Add(-fromLog), maxQueries)
			}
			if err != nil {
				return err
			}
			if len(queries) == 0 {
				return errors.New("no queries to probe")
			}
			p := probe.Probe{DB: db, Workspace: id, Engine: engine, Source: retrieval.PublishedSource(svc, id),
				Judge: probe.ModelJudge{Completer: runtime.ModelProvider(mc, key.Reveal(), os.Getenv)}, MaxPairs: maxPairs, TokenBudget: budget, Floor: floor}
			rep, err := p.Run(cmd.Context(), queries)
			if err != nil {
				return err
			}
			raw, err := json.MarshalIndent(rep, "", "  ")
			if err != nil {
				return err
			}
			if out != "" {
				if err := os.WriteFile(out, append(raw, '\n'), 0o600); err != nil {
					return err
				}
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), string(raw))
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "queries=%d pairs=%d judged=%d cached=%d errors=%d contradictions=%d rate=%.3f [%.3f, %.3f]\n",
				rep.Queries, rep.Pairs, rep.Judged, rep.CacheHits, rep.JudgeErrors, rep.Contradictions, rep.Rate, rep.CILow, rep.CIHigh)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file")
	cmd.Flags().StringVar(&workspace, "workspace", "", "workspace id")
	cmd.Flags().StringVar(&queriesPath, "queries", "", "file with one query per line")
	cmd.Flags().DurationVar(&fromLog, "from-log", 0, "probe the distinct queries agents asked in this period")
	cmd.Flags().IntVar(&maxQueries, "max-queries", 50, "queries to probe")
	cmd.Flags().IntVar(&maxPairs, "max-pairs", probe.DefaultMaxPairs, "pairs to judge")
	cmd.Flags().IntVar(&budget, "token-budget", probe.DefaultTokenBudget, "context budget per query")
	cmd.Flags().Float64Var(&floor, "floor", probe.DefaultFloor, "least confidence of a reported finding")
	cmd.Flags().StringVar(&out, "out", "", "write the report to this file instead of stdout")
	return cmd
}

func readQueries(path string, limit int) ([]string, error) {
	f, err := os.Open(path) // #nosec G304 -- operator-supplied query file
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() && len(out) < min(limit, probe.MaxQueries) {
		if q := strings.TrimSpace(sc.Text()); q != "" && !strings.HasPrefix(q, "#") {
			out = append(out, q)
		}
	}
	return out, sc.Err()
}

// recentQueries are the most asked distinct search and context queries since
// a time, from the redacted query log. A redacted query is skipped.
func recentQueries(ctx context.Context, db *postgres.DB, workspace string, since time.Time, limit int) ([]string, error) {
	var out []string
	err := db.WithWorkspaceRead(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT query_redacted FROM query_logs
			WHERE workspace_id=$1 AND operation IN ('search','context') AND created_at >= $2 AND result_count > 1
			GROUP BY query_redacted ORDER BY count(*) DESC, query_redacted LIMIT $3`, workspace, since, min(limit, probe.MaxQueries)*2)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var q string
			if err := rows.Scan(&q); err != nil {
				return err
			}
			if strings.Contains(q, "[redacted") || policy.Redact(q) != q || policy.RedactPII(q) != q || len(out) == min(limit, probe.MaxQueries) {
				continue
			}
			out = append(out, q)
		}
		return rows.Err()
	})
	return out, err
}
