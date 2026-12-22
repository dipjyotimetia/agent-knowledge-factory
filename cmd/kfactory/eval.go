package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/spf13/cobra"
)

func newEval(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "eval",
		Short: "Measure knowledge: retrieval cases, task replay and strategy ablation",
		Long: `Evaluations score knowledge; they never change it. "retrieval" checks what
search returns. "replay" and "ablate" run agent tasks and are operator actions:
they need operator.actor_id and AKF_OPERATOR_DATABASE_URL.`,
	}
	cmd.AddCommand(newEvalRetrieval(g), newEvalReplay(g), newEvalAblate(g), newEvalLink(g), newEvalShow(g))
	return cmd
}

func newEvalRetrieval(g *globals) *cobra.Command {
	var cases, format string
	cmd := &cobra.Command{
		Use:   "retrieval",
		Short: "Score a golden case file against the published index",
		Long: `Search for every case of a golden case file and check what comes back. The
command exits with code 1 when a critical case fails.`,
		Example: "  kfactory eval retrieval --cases tests/cases.json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, id, err := g.open()
			if err != nil {
				return err
			}
			if cases == "" {
				cases = cfg.Curation.CasesPath
			}
			if cases == "" {
				return errors.New("name a case file with --cases or curation.cases in the config")
			}
			loaded, err := evaluations.Load(cases)
			if err != nil {
				return err
			}
			svc, err := openIndex(cmd.Context(), cfg, id)
			if err != nil {
				return err
			}
			defer svc.DB.Close()
			report, err := evaluations.RunRetrieval(cmd.Context(), loaded, func(ctx context.Context, query string) ([]evaluations.Hit, error) {
				hits, err := svc.Search(ctx, id, query, "", 3)
				if err != nil {
					return nil, err
				}
				var out []evaluations.Hit
				for _, hit := range hits {
					item, err := svc.Get(ctx, id, hit.URI, "")
					if err != nil {
						return nil, err
					}
					out = append(out, evaluations.Hit{URI: item.URI, Body: item.Body})
				}
				return out, nil
			})
			if err != nil {
				return err
			}
			view := map[string]any{"passed": report.Passed, "failed": report.Failed, "critical_failures": report.CriticalFailures}
			if err := emit(cmd, format, view, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "passed=%d failed=%d critical_failures=%d\n", report.Passed, report.Failed, report.CriticalFailures)
				return err
			}); err != nil {
				return err
			}
			if report.CriticalFailures > 0 {
				return fmt.Errorf("%d critical case(s) failed", report.CriticalFailures)
			}
			return nil
		},
	}
	fileFlag(cmd, &cases, "cases", "golden case file (default curation.cases in the config)", "json", "yaml", "yml")
	formatFlag(cmd, &format)
	return cmd
}
