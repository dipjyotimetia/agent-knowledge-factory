package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

// newReleaseService builds the release service for the operator connection.
// Tests replace it with a deterministic forge.
var newReleaseService = func(cfg config.Config, db *postgres.DB) (*publication.Service, error) {
	knowledge, _, err := runtime.NewIndex(cfg, db, os.Getenv)
	if err != nil {
		return nil, err
	}
	return runtime.NewPublication(cfg, db, knowledge, os.Getenv)
}

var errConfirmation = errors.New("confirmation required: pass --yes, or answer the prompt on a terminal")

type controlFlags struct {
	reason, note, sha, format string
	expected                  int64
	yes, quarantinePrevious   bool
}

func newPublication(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "publication",
		Short: "Operate persistent publication control: hold, rollback, resume and quarantine",
		Long: `Publication control is an operator capability. It uses the operator identity in
local configuration (operator.actor_id) and the akf_operator database role
(AKF_OPERATOR_DATABASE_URL). It never writes to Git. Every mutating command needs
--yes (or an interactive confirmation) and, except hold, --expected-generation
from "kfactory publication status".`,
	}
	cmd.AddCommand(newPublicationStatus(g), newPublicationHold(g), newPublicationRollback(g), newPublicationResume(g),
		newPublicationQuarantine(g), newPublicationClearQuarantine(g))
	return cmd
}

func (o *controlFlags) mutating(cmd *cobra.Command, needSHA, needGeneration bool) {
	enumFlag(cmd, &o.reason, "reason", "", "reason code", publication.ReasonCodes()...)
	cmd.Flags().StringVar(&o.note, "note", "", "optional note, at most 200 bytes, never a secret")
	cmd.Flags().Int64Var(&o.expected, "expected-generation", 0, "publication generation that \"kfactory publication status\" printed; the command is refused when it has moved")
	yesFlag(cmd, &o.yes)
	formatFlag(cmd, &o.format)
	required(cmd, "reason")
	if needSHA {
		cmd.Flags().StringVar(&o.sha, "sha", "", "full 40 character commit SHA")
		required(cmd, "sha")
	}
	if needGeneration {
		required(cmd, "expected-generation")
	}
}

func (o *controlFlags) request(cmd *cobra.Command) publication.ControlRequest {
	req := publication.ControlRequest{Reason: o.reason, Note: o.note, SHA: o.sha, QuarantinePrevious: o.quarantinePrevious}
	if cmd.Flags().Changed("expected-generation") {
		generation := o.expected
		req.ExpectedGeneration = &generation
	}
	return req
}

// operate authenticates the local operator from configuration, confirms the
// action, and opens the operator database connection. There is no flag that
// names an actor.
func (o *controlFlags) operate(g *globals, cmd *cobra.Command, action string, run func(context.Context, *publication.Control) (publication.ControlResult, error)) error {
	cfg, err := g.operator()
	if err != nil {
		return err
	}
	operator, err := publication.NewOperator(cfg.Operator.ActorID)
	if err != nil {
		return err
	}
	if err = confirm(cmd, cfg.Workspace.ID, action, o.yes); err != nil {
		return err
	}
	db, err := postgres.Open(cmd.Context(), cfg.Operator.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	svc, err := newReleaseService(cfg, db)
	if err != nil {
		return err
	}
	control, err := publication.NewControl(svc, operator)
	if err != nil {
		return err
	}
	res, err := run(cmd.Context(), control)
	// A refused command still has a result to print: the recorded event and the
	// state it left.
	if res.Kind != "" {
		if printErr := emit(cmd, o.format, res, func(w io.Writer) error { return printResult(w, res) }); printErr != nil && err == nil {
			return printErr
		}
	}
	return friendly(err)
}

func confirm(cmd *cobra.Command, workspace, action string, yes bool) error {
	if yes {
		return nil
	}
	in := cmd.InOrStdin()
	if file, ok := in.(*os.File); ok {
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return errConfirmation
		}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Type the workspace id %q to confirm %s: ", workspace, action)
	type answer struct {
		line string
		err  error
	}
	// The read cannot be cancelled, so it runs aside: an interrupt at the
	// prompt ends the command at once.
	answers := make(chan answer, 1)
	go func() {
		line, err := bufio.NewReader(io.LimitReader(in, 256)).ReadString('\n')
		answers <- answer{line, err}
	}()
	var line string
	select {
	case <-cmd.Context().Done():
		fmt.Fprintln(cmd.ErrOrStderr())
		return cmd.Context().Err()
	case got := <-answers:
		if got.err != nil && got.line == "" {
			fmt.Fprintln(cmd.ErrOrStderr())
			return errConfirmation
		}
		line = got.line
	}
	if strings.TrimSpace(line) != workspace {
		return errors.New("confirmation did not match the workspace id")
	}
	return nil
}

func printResult(out io.Writer, res publication.ControlResult) error {
	fmt.Fprintf(out, "event %s\nkind %s\n", res.EventID, res.Kind)
	fmt.Fprintf(out, "generation %d -> %d\n", res.Before, res.Generation)
	active := res.ActiveSHA
	if active == "" {
		active = "none"
	}
	fmt.Fprintf(out, "active %s\n", active)
	if res.RetrievalUnavailable {
		fmt.Fprintln(out, "retrieval unavailable")
	}
	if res.Replayed {
		fmt.Fprintln(out, "replayed")
	}
	if res.NoChange {
		fmt.Fprintln(out, "no-change")
	}
	if res.OperationID != "" {
		fmt.Fprintf(out, "operation %s\n", res.OperationID)
	}
	if res.Outcome != "" {
		fmt.Fprintf(out, "outcome %s\n", res.Outcome)
	}
	if res.ActiveApplicability != "" {
		fmt.Fprintf(out, "active-applicability %s\n", res.ActiveApplicability)
	}
	return nil
}

// friendly maps domain errors to stable operator guidance. It never prints
// content, only codes.
func friendly(err error) error {
	var target *publication.TargetError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, publication.ErrGeneration):
		return errors.New("the publication generation changed: run `kfactory publication status` and retry with the current generation")
	case errors.As(err, &target) && target.Code == "pruned":
		return errors.New("rollback target refused (pruned): retention deleted that release's index. Choose a retained release from `kfactory publication status`, or publish a revert commit. The workspace stays held; the active pointer is unchanged")
	case errors.As(err, &target):
		return fmt.Errorf("rollback target refused (%s). The workspace stays held; the active pointer is unchanged", target.Code)
	case errors.Is(err, publication.ErrOperatorRole):
		return errors.New("the database connection lacks the akf_operator role")
	default:
		return err
	}
}

func newPublicationStatus(g *globals) *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use: "status", Example: "  kfactory publication status\n  kfactory publication status --format json | jq .generation",
		Short: "Show persisted publication control state without content", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.bound()
			if err != nil {
				return err
			}
			dsn := cfg.Operator.DatabaseURL
			if dsn == "" {
				dsn = cfg.DatabaseURL
			}
			if dsn == "" {
				return errors.New("set AKF_OPERATOR_DATABASE_URL or AKF_DATABASE_URL")
			}
			db, err := postgres.Open(cmd.Context(), dsn)
			if err != nil {
				return err
			}
			defer db.Close()
			svc, err := newReleaseService(cfg, db)
			if err != nil {
				return err
			}
			status, err := svc.Status(cmd.Context())
			if err != nil {
				return err
			}
			targets, err := rollbackTargets(cmd.Context(), svc)
			if err != nil {
				return err
			}
			view := struct {
				publication.Status
				RollbackTargets []rollbackTarget `json:"rollback_targets"`
			}{status, targets}
			return emit(cmd, format, view, func(w io.Writer) error {
				printStatus(w, status)
				printRollbackTargets(w, status, targets)
				return nil
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}

// maxRollbackTargets bounds the retained releases `status` lists.
const maxRollbackTargets = 20

// rollbackTarget is a retained release a rollback may name. Listing it is not
// a promise: rollback revalidates the target (ancestry, withdrawals, sources)
// and refuses it with a stable code.
type rollbackTarget struct {
	SHA         string    `json:"sha"`
	ReleaseID   string    `json:"release_id"`
	InstalledAt time.Time `json:"installed_at"`
}

// rollbackTargets lists the retained releases of the configured repository
// that passed the gate, are not pruned and are not under an open quarantine,
// newest first. It is the same set rollback and resume choose from.
func rollbackTargets(ctx context.Context, svc *publication.Service) ([]rollbackTarget, error) {
	out := []rollbackTarget{}
	err := svc.DB.WithWorkspace(ctx, svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT l.git_sha, (array_agg(l.id::text ORDER BY l.installed_at DESC))[1], max(l.installed_at)
			FROM knowledge_releases l
			JOIN publication_receipts r ON (r.workspace_id,r.candidate_id)=(l.workspace_id,l.receipt_id)
			WHERE l.workspace_id=$1 AND r.outcome='passed' AND lower(l.repository)=lower($2)
			AND l.git_sha ~ '^[a-f0-9]{40}$' AND l.pruned_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM release_quarantines q WHERE q.workspace_id=l.workspace_id AND q.git_sha=l.git_sha AND q.cleared_at IS NULL)
			GROUP BY l.git_sha ORDER BY max(l.installed_at) DESC, l.git_sha LIMIT $3`, svc.Workspace, svc.Identity.Repository, maxRollbackTargets)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (rollbackTarget, error) {
			var t rollbackTarget
			err := row.Scan(&t.SHA, &t.ReleaseID, &t.InstalledAt)
			return t, err
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list rollback targets: %w", err)
	}
	return out, nil
}

func printRollbackTargets(out io.Writer, st publication.Status, targets []rollbackTarget) {
	if len(targets) == 0 {
		fmt.Fprintln(out, "rollback_targets none")
		return
	}
	for _, t := range targets {
		var marks []string
		if t.SHA == st.ActiveSHA {
			marks = append(marks, "active")
		}
		if t.ReleaseID == st.LastSafeReleaseID {
			marks = append(marks, "last-safe")
		}
		label := ""
		if len(marks) > 0 {
			label = " (" + strings.Join(marks, ",") + ")"
		}
		fmt.Fprintf(out, "rollback_target %s release=%s installed_at=%s%s\n", t.SHA, t.ReleaseID, t.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"), label)
	}
	if len(targets) == maxRollbackTargets {
		fmt.Fprintf(out, "rollback_targets truncated at %d\n", maxRollbackTargets)
	}
}

func printStatus(out io.Writer, st publication.Status) {
	none := func(v string) string {
		if v == "" {
			return "none"
		}
		return v
	}
	fmt.Fprintf(out, "workspace %s\nmode %s\ngeneration %d\n", st.Workspace, st.Mode, st.Generation)
	if st.Mode == "held" {
		fmt.Fprintf(out, "hold_reason %s\nhold_actor %s\n", none(st.HoldReasonCode), none(st.HoldActor))
		if st.HeldAt != nil {
			fmt.Fprintf(out, "held_at %s\n", st.HeldAt.UTC().Format("2006-01-02T15:04:05Z"))
		}
	}
	fmt.Fprintf(out, "active_sha %s\nactive_release %s\nlast_safe_release %s\n", none(st.ActiveSHA), none(st.ActiveReleaseID), none(st.LastSafeReleaseID))
	if st.HeadError != "" {
		fmt.Fprintf(out, "head_sha unavailable (%s)\n", st.HeadError)
	} else {
		fmt.Fprintf(out, "head_sha %s\n", none(st.HeadSHA))
	}
	retrieval := "available"
	if st.RetrievalUnavailable {
		retrieval = "unavailable"
	}
	fmt.Fprintf(out, "retrieval %s\n", retrieval)
	fmt.Fprintf(out, "pending_operations %s\n", none(strings.Join(st.PendingOperations, ",")))
	for _, q := range st.Quarantines {
		fmt.Fprintf(out, "quarantine %s %s resolved=%t\n", q.SHA, q.ReasonCode, q.Resolved)
	}
	fmt.Fprintf(out, "withheld %d\n", len(st.Withheld))
	for _, w := range st.Withheld {
		// The path is a repository file name, so it is quoted: it reaches a
		// terminal.
		fmt.Fprintf(out, "withheld_file %q reason=%s serving=%s proposal=%s\n", w.Path, w.Reason, none(w.ServedSHA), none(w.ProposalID))
	}
	fmt.Fprintf(out, "proofs effective=%d inactive=%d invalidated=%d\n",
		st.Proofs.Effective, st.Proofs.Inactive, st.Proofs.Invalidated)
}

func newPublicationHold(g *globals) *cobra.Command {
	var o controlFlags
	cmd := &cobra.Command{
		Use: "hold", Example: "  kfactory publication hold --reason incident",
		Short: "Stop every promotion until an operator resumes", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.operate(g, cmd, "hold", func(ctx context.Context, c *publication.Control) (publication.ControlResult, error) {
				return c.Hold(ctx, o.request(cmd))
			})
		},
	}
	o.mutating(cmd, false, false)
	return cmd
}

func newPublicationRollback(g *globals) *cobra.Command {
	var o controlFlags
	cmd := &cobra.Command{
		Use: "rollback", Example: "  kfactory publication rollback --sha <sha> --reason bad-release --expected-generation 4",
		Short: "Hold, revalidate a previously installed release and serve it", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.operate(g, cmd, "rollback", func(ctx context.Context, c *publication.Control) (publication.ControlResult, error) {
				return c.Rollback(ctx, o.request(cmd))
			})
		},
	}
	o.mutating(cmd, true, true)
	cmd.Flags().BoolVar(&o.quarantinePrevious, "quarantine-previous", false, "also quarantine the release being rolled back from")
	return cmd
}

func newPublicationResume(g *globals) *cobra.Command {
	var o controlFlags
	cmd := &cobra.Command{
		Use: "resume", Example: "  kfactory publication resume --reason remediation-reviewed --expected-generation 5",
		Short: "Validate the current Git head and return to normal mode", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.operate(g, cmd, "resume", func(ctx context.Context, c *publication.Control) (publication.ControlResult, error) {
				return c.Resume(ctx, o.request(cmd))
			})
		},
	}
	o.mutating(cmd, false, true)
	return cmd
}

func newPublicationQuarantine(g *globals) *cobra.Command {
	var o controlFlags
	cmd := &cobra.Command{
		Use: "quarantine", Example: "  kfactory publication quarantine --sha <sha> --reason bad-release --expected-generation 5",
		Short: "Persistently deny a commit and its invalid content", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.operate(g, cmd, "quarantine", func(ctx context.Context, c *publication.Control) (publication.ControlResult, error) {
				return c.Quarantine(ctx, o.request(cmd))
			})
		},
	}
	o.mutating(cmd, true, true)
	return cmd
}

func newPublicationClearQuarantine(g *globals) *cobra.Command {
	var o controlFlags
	cmd := &cobra.Command{
		Use: "clear-quarantine", Example: "  kfactory publication clear-quarantine --sha <sha> --reason false-positive --expected-generation 6",
		Short: "Revalidate a quarantined commit and clear it, without publishing", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.operate(g, cmd, "clear-quarantine", func(ctx context.Context, c *publication.Control) (publication.ControlResult, error) {
				return c.ClearQuarantine(ctx, o.request(cmd))
			})
		},
	}
	o.mutating(cmd, true, true)
	return cmd
}
