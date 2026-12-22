package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/runtime"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/spf13/cobra"
)

// globals holds the persistent flags of the root command. Every command that
// reads the configuration resolves it here, so --config, AKF_CONFIG and
// --workspace mean the same everywhere.
type globals struct {
	configPath, workspace string
}

var (
	errNoDatabase        = errors.New("a database connection is not configured: set AKF_DATABASE_URL")
	errWorkspaceMismatch = errors.New("the workspace must be named in the config and match --workspace")
)

func (g *globals) bind(root *cobra.Command) {
	root.PersistentFlags().StringVarP(&g.configPath, "config", "c", "", "config file (default $AKF_CONFIG)")
	root.PersistentFlags().StringVarP(&g.workspace, "workspace", "w", "", "workspace id (default workspace.workspace_id in the config)")
	_ = root.MarkPersistentFlagFilename("config", "yaml", "yml")
}

// load reads the configuration without resolving the audit key, for commands
// that write no audit record.
func (g *globals) load() (config.Config, error) {
	path := g.configPath
	if path == "" {
		path = os.Getenv("AKF_CONFIG")
	}
	cfg, err := runtime.LoadConfig(path, os.Getenv)
	if err != nil {
		return config.Config{}, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

// open reads the configuration, sets the audit key and returns the workspace
// the command works on: --workspace, or the configured one.
func (g *globals) open() (config.Config, string, error) {
	cfg, err := g.load()
	if err != nil {
		return cfg, "", err
	}
	if err := audit.Setup(audit.KeyConfig(cfg.Audit), os.Getenv); err != nil {
		return config.Config{}, "", fmt.Errorf("audit key: %w", err)
	}
	id := g.workspace
	if id == "" {
		id = cfg.Workspace.ID
	}
	return cfg, id, nil
}

// bound is open for commands that act only on the configured workspace:
// --workspace may repeat its id, never choose another.
func (g *globals) bound() (config.Config, error) {
	cfg, id, err := g.open()
	if err != nil {
		return cfg, err
	}
	if cfg.Workspace.ID == "" || id != cfg.Workspace.ID {
		return cfg, errWorkspaceMismatch
	}
	return cfg, domain.ValidateWorkspaceID(id)
}

// app is bound plus a connection with the application role.
func (g *globals) app(cmd *cobra.Command) (config.Config, *postgres.DB, error) {
	cfg, err := g.bound()
	if err != nil {
		return cfg, nil, err
	}
	if cfg.DatabaseURL == "" {
		return cfg, nil, errNoDatabase
	}
	db, err := postgres.Open(cmd.Context(), cfg.DatabaseURL)
	return cfg, db, err
}

// operator is bound for an operator action. The identity comes from the
// configuration; no flag names an actor.
func (g *globals) operator() (config.Config, error) {
	cfg, err := g.bound()
	if err != nil {
		return cfg, err
	}
	if cfg.Operator.ActorID == "" || cfg.Operator.DatabaseURL == "" {
		return cfg, errors.New("this is an operator action: it needs operator.actor_id in the config and AKF_OPERATOR_DATABASE_URL")
	}
	return cfg, nil
}

// operatorDB is operator, then the confirmation of action (none when action
// is empty), then a connection with the operator role.
func (g *globals) operatorDB(cmd *cobra.Command, action string, yes bool) (config.Config, *postgres.DB, error) {
	cfg, err := g.operator()
	if err != nil {
		return cfg, nil, err
	}
	if action != "" {
		if err := confirm(cmd, cfg.Workspace.ID, action, yes); err != nil {
			return cfg, nil, err
		}
	}
	db, err := postgres.Open(cmd.Context(), cfg.Operator.DatabaseURL)
	return cfg, db, err
}

// enum is a string flag with a fixed set of values. A value outside the set is
// a usage error, before the command reads any configuration.
type enum struct {
	value   *string
	allowed []string
}

func (e enum) String() string {
	if e.value == nil {
		return ""
	}
	return *e.value
}

func (e enum) Set(v string) error {
	if !slices.Contains(e.allowed, v) {
		return errors.New("must be one of " + strings.Join(e.allowed, ", "))
	}
	*e.value = v
	return nil
}

func (e enum) Type() string { return "string" }

// enumFlag adds an enum flag whose usage lists the values and which completes
// to them.
func enumFlag(cmd *cobra.Command, p *string, name, value, usage string, allowed ...string) {
	*p = value
	cmd.Flags().Var(enum{p, allowed}, name, usage+": "+strings.Join(allowed, ", "))
	_ = cmd.RegisterFlagCompletionFunc(name, cobra.FixedCompletions(allowed, cobra.ShellCompDirectiveNoFileComp))
}

// fileFlag adds a flag that names a file, and completes to files with one of
// the extensions, or to any file when none is given.
func fileFlag(cmd *cobra.Command, p *string, name, usage string, extensions ...string) {
	cmd.Flags().StringVar(p, name, "", usage)
	if len(extensions) > 0 {
		_ = cmd.MarkFlagFilename(name, extensions...)
		return
	}
	_ = cmd.RegisterFlagCompletionFunc(name, completeFiles)
}

// completeFiles leaves completion to the shell, which completes file names.
// Everywhere else the root command turns that off.
func completeFiles(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return nil, cobra.ShellCompDirectiveDefault
}

func required(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err) // a flag name that does not exist is a programming error
		}
	}
}

func yesFlag(cmd *cobra.Command, p *bool) {
	cmd.Flags().BoolVarP(p, "yes", "y", false, "confirm without a prompt")
}
