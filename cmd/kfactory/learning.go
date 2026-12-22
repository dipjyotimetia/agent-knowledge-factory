package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

type learningFlags struct {
	status, kind, cursor, reason, note, format string
	limit                                      int
	yes                                        bool
}

func newLearning(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "learning",
		Short: "Inspect and operate proactive gap discovery (learning candidates)",
		Long: `Learning candidates are hypotheses derived from experience events. They are never
evidence and cannot publish. list, show, status and scan use the application
database role. dismiss is an operator action: it uses operator.actor_id and the
akf_operator database role (AKF_OPERATOR_DATABASE_URL), needs a reason code and
needs --yes or an interactive confirmation.`,
	}
	cmd.AddCommand(newLearningList(g), newLearningShow(g), newLearningStatus(g), newLearningScan(g), newLearningDismiss(g), newLearningResolve(g))
	return cmd
}

// openLearning opens the learning service with the application role, or as the
// operator after confirming action. Discovery being disabled does not stop
// anyone from reviewing what is already stored. The caller closes the database.
func openLearning(cmd *cobra.Command, g *globals, action string, yes bool) (*discovery.Service, config.Config, *postgres.DB, error) {
	var cfg config.Config
	var db *postgres.DB
	var err error
	if action == "" {
		cfg, db, err = g.app(cmd)
	} else {
		cfg, db, err = g.operatorDB(cmd, action, yes)
	}
	if err != nil {
		return nil, cfg, nil, err
	}
	svc := discovery.New(db, cfg.Workspace.ID, cfg.Learning)
	procedure.Enable(svc, cfg.Learning)
	svc.Feedback = feedback.Discovery{Store: feedback.Store{DB: db}, Workspace: cfg.Workspace.ID}
	return svc, cfg, db, nil
}

func newLearningList(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Example: `  kfactory learning list --status eligible`,
		Short:   "List candidates, newest last, 100 per page (--status eligible shows the backlog)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			filter, err := discovery.ParseFilter(f.status, f.kind)
			if err != nil {
				return asUsage(err)
			}
			after, err := experience.ParseCursor(f.cursor)
			if err != nil {
				return usagef("invalid --cursor")
			}
			svc, _, db, err := openLearning(cmd, g, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			views, err := svc.List(cmd.Context(), filter, after, f.limit)
			if err != nil {
				return err
			}
			body := map[string]any{"candidates": views}
			if views == nil {
				body["candidates"] = []discovery.View{}
			}
			if len(views) > 0 && len(views) == clamp(f.limit) {
				body["next_cursor"] = discovery.ViewCursor(views[len(views)-1]).String()
			}
			return emit(cmd, f.format, body, nil)
		},
	}
	formatFlag(cmd, &f.format)
	enumFlag(cmd, &f.status, "status", "", "only this status", "observed", "eligible", "linked", "dismissed", "expired")
	enumFlag(cmd, &f.kind, "kind", "", "only this kind", "retrieval-miss", "recurring-knowledge-failure", "human-correction", "human-flag",
		"repeated-tool-misuse", "drift", "procedure-opportunity", "knowledge-conflict")
	cmd.Flags().StringVar(&f.cursor, "cursor", "", "next_cursor from a previous page")
	cmd.Flags().IntVar(&f.limit, "limit", 100, "page size, at most 100")
	return cmd
}

func clamp(limit int) int {
	if limit <= 0 || limit > 100 {
		return 100
	}
	return limit
}

func newLearningShow(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "show <candidate-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory learning show 8f2c1d0e-0f5e-4a47-8f7e-6a3f3a4f9c11 --format json`,
		Short:   "Show one candidate and its evidencing events",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, db, err := openLearning(cmd, g, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			detail, err := svc.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return emit(cmd, f.format, detail, nil)
		},
	}
	formatFlag(cmd, &f.format)
	return cmd
}

func newLearningStatus(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "status", Args: cobra.NoArgs,
		Example: `  kfactory learning status`,
		Short:   "Print detector lag, candidate outcomes, quota and classification counters",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, db, err := openLearning(cmd, g, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			st, err := svc.Status(cmd.Context())
			if err != nil {
				return err
			}
			return emit(cmd, f.format, st, nil)
		},
	}
	formatFlag(cmd, &f.format)
	return cmd
}

func newLearningScan(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "scan", Args: cobra.NoArgs,
		Example: `  kfactory learning scan`,
		Short:   "Run one bounded detector scan now (records candidates, creates no gap)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, db, err := openLearning(cmd, g, "", false)
			if err != nil {
				return err
			}
			defer db.Close()
			res, err := svc.Scan(cmd.Context())
			if errors.Is(err, discovery.ErrDisabled) {
				return errors.New("learning.discovery_enabled is false")
			}
			if err != nil {
				return err
			}
			return emit(cmd, f.format, res, nil)
		},
	}
	formatFlag(cmd, &f.format)
	return cmd
}

func newLearningDismiss(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "dismiss <candidate-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory learning dismiss 8f2c1d0e-0f5e-4a47-8f7e-6a3f3a4f9c11 --reason known-issue`,
		Short:   "Dismiss an observed or eligible candidate with a reason (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, cfg, db, err := openLearning(cmd, g, "dismissal of learning candidate "+args[0], f.yes)
			if err != nil {
				return err
			}
			defer db.Close()
			err = svc.Dismiss(cmd.Context(), args[0], cfg.Operator.ActorID, f.reason, f.note)
			switch {
			case errors.Is(err, discovery.ErrOperatorRequired):
				return errors.New("the database connection lacks the akf_operator role")
			case errors.Is(err, discovery.ErrInvalidInput):
				return fmt.Errorf("invalid reason or note: reason must be one of %s and the note at most 200 bytes with no secret", strings.Join(discovery.DismissReasons(), ", "))
			case errors.Is(err, discovery.ErrNotDismissable):
				return errors.New("only observed and eligible candidates can be dismissed")
			case err != nil:
				return err
			}
			return emit(cmd, f.format, map[string]any{"dismissed": args[0]}, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "dismissed %s\n", args[0])
				return err
			})
		},
	}
	formatFlag(cmd, &f.format)
	enumFlag(cmd, &f.reason, "reason", "", "reason code", discovery.DismissReasons()...)
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	yesFlag(cmd, &f.yes)
	required(cmd, "reason")
	return cmd
}

func newLearningResolve(g *globals) *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "resolve <candidate-id>", Args: cobra.ExactArgs(1),
		Example: `  kfactory learning resolve 8f2c1d0e-0f5e-4a47-8f7e-6a3f3a4f9c11 --reason fixed-upstream`,
		Short:   "Resolve the counterexamples that block a procedure candidate (operator)",
		Long: `A procedure candidate (kind procedure-opportunity) is blocked while the same
action pattern has an unresolved counterexample: a run that failed its
independent check or was durably corrected. An operator who has reviewed them
may resolve them with a reason code. They stay on record, marked resolved, and
the candidate is evaluated again. This needs operator.actor_id and the
akf_operator database role.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, cfg, db, err := openLearning(cmd, g, "resolution of the counterexamples of procedure candidate "+args[0], f.yes)
			if err != nil {
				return err
			}
			defer db.Close()
			n, err := (procedure.Store{DB: svc.DB, Workspace: cfg.Workspace.ID}).ResolveCounterexamples(cmd.Context(), args[0], cfg.Operator.ActorID, f.reason)
			switch {
			case errors.Is(err, procedure.ErrOperatorRequired):
				return errors.New("the database connection lacks the akf_operator role")
			case errors.Is(err, procedure.ErrInvalidInput):
				return fmt.Errorf("invalid reason: it must be one of %s", strings.Join(procedure.ResolveReasons(), ", "))
			case errors.Is(err, procedure.ErrNotFound):
				return errors.New("procedure candidate not found")
			case err != nil:
				return err
			}
			if err := svc.Reevaluate(cmd.Context(), args[0]); err != nil {
				return err
			}
			return emit(cmd, f.format, map[string]any{"candidate_id": args[0], "resolved": n}, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "resolved %d counterexample(s) of %s\n", n, args[0])
				return err
			})
		},
	}
	formatFlag(cmd, &f.format)
	enumFlag(cmd, &f.reason, "reason", "", "reason code", procedure.ResolveReasons()...)
	yesFlag(cmd, &f.yes)
	required(cmd, "reason")
	return cmd
}
