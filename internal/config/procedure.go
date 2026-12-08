package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Procedure mining (KF-30) defaults and hard ceilings.
const (
	ProcedureDefaultMinRuns = 3
	ProcedureMaxMinRuns     = 100
	ProcedureDefaultWindow  = 14 * 24 * time.Hour
	ProcedureMaxWindow      = 30 * 24 * time.Hour
	ProcedureDefaultPerDay  = 5
	ProcedureMaxPerDay      = 20
	ProcedureMaxTools       = 32
	ProcedureMaxAliases     = 8
)

// ProcedureTool is one tool a successful procedure may contain. It is trusted
// configuration. Purpose and ParamSchema are stable identifiers that describe
// what the tool is for and what shape its arguments have. They never hold an
// argument value. Aliases are other names the same tool is reported under.
type ProcedureTool struct {
	Name        string   `yaml:"name"`
	Aliases     []string `yaml:"aliases"`
	Purpose     string   `yaml:"purpose"`
	ParamSchema string   `yaml:"params_schema"`
}

var procedureIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

// NormalizeToolName maps a reported tool name onto the form used for alias
// matching: lower case, with every run of other characters as one underscore.
func NormalizeToolName(name string) string {
	var b strings.Builder
	sep := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			sep = false
			b.WriteRune(r)
			continue
		}
		sep = true
	}
	return b.String()
}

// privilegedTokens name actions a learned procedure must never contain: a
// destructive change, a data export, a bypass of authentication or
// authorisation, a raw payload, or access to a credential. A tool whose name
// has one of these words is refused whatever the allowlist says. A successful
// run is not permission to repeat a privileged action.
var privilegedTokens = map[string]struct{}{
	"delete": {}, "drop": {}, "truncate": {}, "purge": {}, "wipe": {}, "destroy": {}, "erase": {}, "kill": {}, "rm": {},
	"export": {}, "dump": {}, "exfil": {}, "exfiltrate": {}, "download": {}, "upload": {},
	"sudo": {}, "root": {}, "admin": {}, "bypass": {}, "override": {}, "impersonate": {}, "grant": {}, "revoke": {}, "escalate": {},
	"privilege": {}, "privileged": {}, "shell": {}, "exec": {}, "eval": {}, "unsafe": {}, "force": {},
	"raw": {}, "payload": {}, "secret": {}, "secrets": {}, "credential": {}, "credentials": {}, "token": {}, "password": {},
}

// PrivilegedTool reports whether a tool name carries a privileged token.
func PrivilegedTool(name string) bool {
	for tok := range strings.SplitSeq(NormalizeToolName(name), "_") {
		if _, bad := privilegedTokens[tok]; bad {
			return true
		}
	}
	return false
}

// ProcedureOptions are the resolved procedure mining parameters.
type ProcedureOptions struct {
	Enabled bool
	MinRuns int
	Window  time.Duration
	PerDay  int
	Tools   []ProcedureTool
}

// Procedure returns the options with defaults applied. Call Validate first.
func (l Learning) Procedure() ProcedureOptions {
	opts := ProcedureOptions{Enabled: l.ProcedureMiningEnabled, MinRuns: ProcedureDefaultMinRuns, Window: ProcedureDefaultWindow,
		PerDay: ProcedureDefaultPerDay, Tools: l.ProcedureTools}
	if l.ProcedureMinRuns > 0 {
		opts.MinRuns = l.ProcedureMinRuns
	}
	if l.ProcedureWindow != "" {
		if d, err := time.ParseDuration(l.ProcedureWindow); err == nil {
			opts.Window = d
		}
	}
	if l.ProcedureMaxPerDay > 0 {
		opts.PerDay = l.ProcedureMaxPerDay
	}
	return opts
}

func (l Learning) validateProcedure() error {
	if l.ProcedureMinRuns != 0 && (l.ProcedureMinRuns < 2 || l.ProcedureMinRuns > ProcedureMaxMinRuns) {
		return fmt.Errorf("learning procedure_min_runs must be between 2 and %d", ProcedureMaxMinRuns)
	}
	if l.ProcedureWindow != "" {
		d, err := time.ParseDuration(l.ProcedureWindow)
		if err != nil {
			return errors.New("learning procedure_window must be a duration")
		}
		if d < time.Hour || d > ProcedureMaxWindow {
			return errors.New("learning procedure_window must be between 1h and 720h")
		}
	}
	if l.ProcedureMaxPerDay < 0 || l.ProcedureMaxPerDay > ProcedureMaxPerDay {
		return fmt.Errorf("learning procedure_max_candidates_per_day must be at most %d", ProcedureMaxPerDay)
	}
	if len(l.ProcedureTools) > ProcedureMaxTools {
		return fmt.Errorf("learning procedure_tools lists more than %d tools", ProcedureMaxTools)
	}
	seen := map[string]string{}
	for _, t := range l.ProcedureTools {
		name := NormalizeToolName(t.Name)
		if !procedureIDPattern.MatchString(name) {
			return fmt.Errorf("learning procedure_tools name %q is not a plain tool identifier", t.Name)
		}
		if len(t.Aliases) > ProcedureMaxAliases {
			return fmt.Errorf("learning procedure_tools %s has more than %d aliases", name, ProcedureMaxAliases)
		}
		for _, id := range []string{t.Purpose, t.ParamSchema} {
			if id != "" && !procedureIDPattern.MatchString(strings.ReplaceAll(strings.ToLower(id), "-", "_")) {
				return fmt.Errorf("learning procedure_tools %s purpose and params_schema must be plain identifiers", name)
			}
		}
		for _, alias := range append([]string{t.Name}, t.Aliases...) {
			norm := NormalizeToolName(alias)
			if !procedureIDPattern.MatchString(norm) {
				return fmt.Errorf("learning procedure_tools %s has an invalid alias", name)
			}
			if PrivilegedTool(norm) {
				return fmt.Errorf("learning procedure_tools %s names a privileged action and cannot be learned", name)
			}
			if owner, dup := seen[norm]; dup && owner != name {
				return fmt.Errorf("learning procedure_tools alias %q is used by %s and %s", norm, owner, name)
			}
			seen[norm] = name
		}
	}
	return nil
}
