package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

type learningFlags struct {
	configPath, workspace, status, kind, cursor, reason, note string
	limit                                                     int
	yes                                                       bool
}

func newLearning() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "learning",
		Short: "Inspect and operate proactive gap discovery (learning candidates)",
		Long: `Learning candidates are hypotheses derived from experience events. They are never
evidence and cannot publish. list, show, status and scan use the application
database role. dismiss is an operator action: it uses operator.actor_id and the
akf_operator database role (AKF_OPERATOR_DATABASE_URL), needs a reason code and
needs --yes or an interactive confirmation.`,
	}
	cmd.AddCommand(newLearningList(), newLearningShow(), newLearningStatus(), newLearningScan(), newLearningDismiss(), newLearningResolve())
	return cmd
}

func (f *learningFlags) common(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.configPath, "config", "", "trusted workspace config file")
	cmd.Flags().StringVar(&f.workspace, "workspace", "", "must match workspace.workspace_id in the config")
}

// learningService builds the service for a connection. Reading needs only the
// application role. Discovery being disabled does not stop an operator from
// reviewing what is already stored.
func (f *learningFlags) service(cmd *cobra.Command, operator bool) (*discovery.Service, config.Config, func(), error) {
	cfg, id, err := loadOps(f.configPath, f.workspace)
	if err != nil {
		return nil, cfg, nil, err
	}
	dsn := cfg.DatabaseURL
	if operator {
		if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
			return nil, cfg, nil, errors.New("dismissal needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
		}
		dsn = cfg.Operator.DatabaseURL
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return nil, cfg, nil, errors.New("the workspace must be named in the config and match --workspace")
	}
	if err := domain.ValidateWorkspaceID(id); err != nil {
		return nil, cfg, nil, err
	}
	if dsn == "" {
		return nil, cfg, nil, errors.New("a database connection is not configured")
	}
	db, err := postgres.Open(cmd.Context(), dsn)
	if err != nil {
		return nil, cfg, nil, err
	}
	svc := discovery.New(db, id, cfg.Learning)
	procedure.Enable(svc, cfg.Learning)
	svc.Feedback = feedback.Discovery{Store: feedback.Store{DB: db}, Workspace: id}
	return svc, cfg, db.Close, nil
}

func printJSON(out io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(raw))
	return err
}

func newLearningList() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		Short: "List candidates, newest last, 100 per page (--status eligible shows the backlog)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, closeDB, err := f.service(cmd, false)
			if err != nil {
				return err
			}
			defer closeDB()
			filter, err := discovery.ParseFilter(f.status, f.kind)
			if err != nil {
				return err
			}
			after, err := experience.ParseCursor(f.cursor)
			if err != nil {
				return errors.New("invalid cursor")
			}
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
			return printJSON(cmd.OutOrStdout(), body)
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.status, "status", "", "observed, eligible, linked, dismissed or expired")
	cmd.Flags().StringVar(&f.kind, "kind", "", "candidate kind")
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

func newLearningShow() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "show <candidate-id>", Args: cobra.ExactArgs(1),
		Short: "Show one candidate and its evidencing events",
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, _, closeDB, err := f.service(cmd, false)
			if err != nil {
				return err
			}
			defer closeDB()
			detail, err := svc.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), detail)
		},
	}
	f.common(cmd)
	return cmd
}

func newLearningStatus() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "status", Args: cobra.NoArgs,
		Short: "Print detector lag, candidate outcomes, quota and classification counters",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, closeDB, err := f.service(cmd, false)
			if err != nil {
				return err
			}
			defer closeDB()
			st, err := svc.Status(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), st)
		},
	}
	f.common(cmd)
	return cmd
}

func newLearningScan() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "scan", Args: cobra.NoArgs,
		Short: "Run one bounded detector scan now (records candidates, creates no gap)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, _, closeDB, err := f.service(cmd, false)
			if err != nil {
				return err
			}
			defer closeDB()
			res, err := svc.Scan(cmd.Context())
			if errors.Is(err, discovery.ErrDisabled) {
				return errors.New("learning.discovery_enabled is false")
			}
			if err != nil {
				return err
			}
			return printJSON(cmd.OutOrStdout(), res)
		},
	}
	f.common(cmd)
	return cmd
}

func newLearningDismiss() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "dismiss <candidate-id>", Args: cobra.ExactArgs(1),
		Short: "Dismiss an observed or eligible candidate with a reason (operator)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, id, err := loadOps(f.configPath, f.workspace)
			if err != nil {
				return err
			}
			if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
				return errors.New("the workspace must be named in the config and match --workspace")
			}
			if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
				return errors.New("dismissal needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
			}
			if err = confirm(cmd, id, "dismissal of learning candidate "+args[0], f.yes); err != nil {
				return err
			}
			svc, _, closeDB, err := f.service(cmd, true)
			if err != nil {
				return err
			}
			defer closeDB()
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
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "dismissed %s\n", args[0])
			return err
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code: "+strings.Join(discovery.DismissReasons(), ", "))
	cmd.Flags().StringVar(&f.note, "note", "", "optional note, at most 200 bytes, never a secret")
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

func newLearningResolve() *cobra.Command {
	var f learningFlags
	cmd := &cobra.Command{
		Use: "resolve <candidate-id>", Args: cobra.ExactArgs(1),
		Short: "Resolve the counterexamples that block a procedure candidate (operator)",
		Long: `A procedure candidate (kind procedure-opportunity) is blocked while the same
action pattern has an unresolved counterexample: a run that failed its
independent check or was durably corrected. An operator who has reviewed them
may resolve them with a reason code. They stay on record, marked resolved, and
the candidate is evaluated again. This needs operator.actor_id and the
akf_operator database role.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, id, err := loadOps(f.configPath, f.workspace)
			if err != nil {
				return err
			}
			if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
				return errors.New("the workspace must be named in the config and match --workspace")
			}
			if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
				return errors.New("resolving needs operator.actor_id and AKF_OPERATOR_DATABASE_URL")
			}
			if err = confirm(cmd, id, "resolution of the counterexamples of procedure candidate "+args[0], f.yes); err != nil {
				return err
			}
			svc, _, closeDB, err := f.service(cmd, true)
			if err != nil {
				return err
			}
			defer closeDB()
			n, err := (procedure.Store{DB: svc.DB, Workspace: id}).ResolveCounterexamples(cmd.Context(), args[0], cfg.Operator.ActorID, f.reason)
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
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "resolved %d counterexample(s) of %s\n", n, args[0])
			return err
		},
	}
	f.common(cmd)
	cmd.Flags().StringVar(&f.reason, "reason", "", "stable reason code: "+strings.Join(procedure.ResolveReasons(), ", "))
	cmd.Flags().BoolVar(&f.yes, "yes", false, "confirm without a prompt")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}
