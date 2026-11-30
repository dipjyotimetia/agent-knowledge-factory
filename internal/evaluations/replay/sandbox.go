package replay

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// Sandbox runs one fixed evaluator suite against a generated patch, for the
// rare case that a case's success depends on a fixture's own tests. It is off
// by default and no sandbox dependency ships in the default build: a case that
// needs one is invalid, never passed, when none is configured. The sandbox is
// never given source instructions or skill scripts to run. It runs only the
// operator's fixed command for the suite id.
type Sandbox interface {
	RunFixedSuite(ctx context.Context, suite, patch string) (bool, error)
}

// ErrSandboxUnavailable is returned when a sandbox is configured but this
// build carries no executor for it.
var ErrSandboxUnavailable = errors.New("replay: no sandbox executor is built in")

// SandboxSpec is the policy an operator-supplied sandbox must satisfy. Every
// isolation property is required: the validator refuses a spec that relaxes
// one, so a misconfiguration cannot silently widen what generated code may do.
type SandboxSpec struct {
	Enabled       bool `yaml:"enabled" json:"enabled"`
	NonRoot       bool `yaml:"non_root" json:"non_root"`
	ReadOnlyBase  bool `yaml:"read_only_base" json:"read_only_base"`
	WritableTemp  bool `yaml:"isolated_writable_temp" json:"isolated_writable_temp"`
	NoNetwork     bool `yaml:"no_network" json:"no_network"`
	NoHostMounts  bool `yaml:"no_host_mounts" json:"no_host_mounts"`
	NoCredentials bool `yaml:"no_credentials" json:"no_credentials"`
	TimeoutMS     int  `yaml:"timeout_ms" json:"timeout_ms"`
	MaxMemoryMB   int  `yaml:"max_memory_mb" json:"max_memory_mb"`
	MaxProcesses  int  `yaml:"max_processes" json:"max_processes"`
	// Suites maps a suite id to its fixed argv. The command is configuration,
	// never read from a pull request, a skill or a retrieved document.
	Suites map[string][]string `yaml:"suites" json:"suites"`
}

// Validate refuses an unsafe or incomplete sandbox policy. A disabled spec is
// valid and means no sandbox.
func (s SandboxSpec) Validate() error {
	if !s.Enabled {
		return nil
	}
	for name, ok := range map[string]bool{
		"non_root": s.NonRoot, "read_only_base": s.ReadOnlyBase, "isolated_writable_temp": s.WritableTemp,
		"no_network": s.NoNetwork, "no_host_mounts": s.NoHostMounts, "no_credentials": s.NoCredentials,
	} {
		if !ok {
			return fmt.Errorf("sandbox: %s must be true", name)
		}
	}
	switch {
	case s.TimeoutMS < 100 || s.TimeoutMS > 120_000:
		return errors.New("sandbox: timeout_ms must be 100 to 120000")
	case s.MaxMemoryMB < 16 || s.MaxMemoryMB > 4096:
		return errors.New("sandbox: max_memory_mb must be 16 to 4096")
	case s.MaxProcesses < 1 || s.MaxProcesses > 64:
		return errors.New("sandbox: max_processes must be 1 to 64")
	case len(s.Suites) == 0:
		return errors.New("sandbox: at least one fixed suite is required")
	}
	for id, argv := range s.Suites {
		if !caseIDPattern.MatchString(id) || len(argv) == 0 || !path.IsAbs(argv[0]) {
			return fmt.Errorf("sandbox: suite %q needs an absolute executable path", id)
		}
		if shell := path.Base(argv[0]); slices.Contains([]string{"sh", "bash", "zsh", "dash", "ksh", "fish", "env", "eval"}, shell) {
			return fmt.Errorf("sandbox: suite %q names a shell", id)
		}
		for _, a := range argv[1:] {
			if a == "-c" || strings.ContainsAny(a, "|;&$`\n") {
				return fmt.Errorf("sandbox: suite %q has a shell-style argument", id)
			}
		}
	}
	return nil
}

// NewSandbox returns the configured sandbox. A disabled spec yields nil. An
// enabled one is validated and then refused with ErrSandboxUnavailable: the
// executor is a deployment concern (a container runtime), not a dependency of
// this build.
func NewSandbox(spec SandboxSpec) (Sandbox, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if !spec.Enabled {
		return nil, nil
	}
	return nil, ErrSandboxUnavailable
}
