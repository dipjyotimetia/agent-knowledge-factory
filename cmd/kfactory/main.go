// Command kfactory is the operator CLI.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/spf13/cobra"
)

// Exit codes. They are part of the interface: scripts branch on them.
const (
	exitOK          = 0
	exitFailure     = 1   // the command ran and failed, or refused
	exitUsage       = 2   // the command line is wrong; nothing ran
	exitInterrupted = 130 // stopped by SIGINT or SIGTERM
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal cancels the command. After it the default handling is
	// back, so a second one ends a command that does not stop.
	context.AfterFunc(ctx, stop)
	code := run(ctx, newRoot(), os.Stderr)
	stop()
	os.Exit(code)
}

// run executes root, reports its error once on stderr and returns the exit
// code.
func run(ctx context.Context, root *cobra.Command, stderr io.Writer) int {
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return exitOK
	}
	fmt.Fprintln(stderr, "error:", err)
	var usage *usageError
	switch {
	case errors.As(err, &usage):
		fmt.Fprintf(stderr, "run '%s --help' for usage\n", cmd.CommandPath())
		return exitUsage
	case ctx.Err() != nil:
		return exitInterrupted
	}
	return exitFailure
}

// usageError is a mistake on the command line, found before the command did
// anything.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &usageError{fmt.Errorf(format, args...)}
}

func asUsage(err error) error {
	if err == nil {
		return nil
	}
	return &usageError{err}
}

// Command groups of the root help, in this order.
const (
	groupSetup     = "setup"
	groupKnowledge = "knowledge"
	groupLearning  = "learning"
	groupOperate   = "operate"
)

func newRoot() *cobra.Command {
	g := &globals{}
	root := &cobra.Command{
		Use:   "kfactory",
		Short: "Operate the Agent Knowledge Factory",
		Long: `kfactory is the operator CLI of the Agent Knowledge Factory. It sets up a
workspace, checks and publishes approved knowledge, and is the only place where
publication is held, rolled back or resumed.

Settings come from the config file (--config or AKF_CONFIG) and the environment.
Results go to standard output, and errors, warnings and prompts to standard
error. Commands print text for people; --format json prints one JSON document
for scripts.

Exit codes: 0 success, 1 the command failed or refused, 2 a usage error,
130 interrupted.`,
		Example: `  kfactory init --config config.yaml
  kfactory index --bootstrap --run --config config.yaml
  kfactory publication status --config config.yaml --format json`,
		Version: buildinfo.Version,
		// A runtime error is the message alone: the usage text would bury it.
		// run prints the error once.
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			// Cobra checks these after this hook, where they could not be told
			// from a failure of the command itself.
			if err := errors.Join(cmd.ValidateRequiredFlags(), cmd.ValidateFlagGroups()); err != nil {
				return asUsage(err)
			}
			// config.Load honours AKF_DEV for every command, as in factoryd and the worker.
			if config.Truthy(os.Getenv("AKF_DEV")) {
				fmt.Fprintln(cmd.ErrOrStderr(), "warning: AKF_DEV is enabled; development tokens are accepted and safety checks are relaxed. Do not use it in production.")
			}
			return nil
		},
	}
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return asUsage(err) })
	root.CompletionOptions.SetDefaultShellCompDirective(cobra.ShellCompDirectiveNoFileComp)
	g.bind(root)

	root.AddGroup(
		&cobra.Group{ID: groupSetup, Title: "Set up:"},
		&cobra.Group{ID: groupKnowledge, Title: "Knowledge:"},
		&cobra.Group{ID: groupLearning, Title: "Gaps, feedback and learning:"},
		&cobra.Group{ID: groupOperate, Title: "Operate:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, cmd := range cmds {
			cmd.GroupID = group
		}
		root.AddCommand(cmds...)
	}
	add(groupSetup, newInit(g), newPreflight(g))
	add(groupKnowledge, newValidate(), newImport(), newIndexCmd(g), newSearch(g), newExplain(g), newKnowledge(g), newSources(g), newEval(g))
	add(groupLearning, newGaps(g), newCurate(g), newFeedback(g), newExperience(g), newTraces(g), newLearning(g), newMetrics(g))
	add(groupOperate, newPublication(g), newJobs(g), newRetain(g), newExport(g), newAudit(g), newErasure(g), newLegalHold(g))
	root.AddCommand(newVersion())
	// Cobra adds these two itself, but only when it runs, after finish.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	finish(root)
	return root
}

// finish applies the rules every command shares: a parent refuses an unknown
// subcommand instead of printing its help with exit code 0, and a wrong
// argument count is a usage error.
func finish(cmd *cobra.Command) {
	for _, child := range cmd.Commands() {
		finish(child)
	}
	if cmd.HasSubCommands() && !cmd.Runnable() {
		cmd.SuggestionsMinimumDistance = 2
		cmd.Args = unknownCommand
		cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
		return
	}
	if cmd.Name() == "help" {
		cmd.Args = func(cmd *cobra.Command, given []string) error {
			parent, rest, err := cmd.Root().Find(given)
			if err != nil {
				return asUsage(err)
			}
			if len(rest) > 0 {
				return unknownCommand(parent, rest)
			}
			return nil
		}
		return
	}
	if args := cmd.Args; args != nil {
		cmd.Args = func(cmd *cobra.Command, given []string) error { return asUsage(args(cmd, given)) }
	}
}

func unknownCommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if near := cmd.SuggestionsFor(args[0]); len(near) > 0 {
		msg += "; did you mean " + strings.Join(near, " or ") + "?"
	}
	return usagef("%s", msg)
}
