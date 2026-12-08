package procedure

import (
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// ToolClass is how policy treats a reported tool name.
type ToolClass int

// Tool classes.
const (
	// ToolUnknown is a name that is neither allowed nor privileged. A pattern
	// that contains it is not learned.
	ToolUnknown ToolClass = iota
	ToolAllowed
	// ToolPrivileged names a destructive, exporting or authentication-bypassing
	// action. It is refused whatever the allowlist says.
	ToolPrivileged
)

// Tool is an allowed tool in canonical form.
type Tool struct {
	Name        string
	Purpose     string
	ParamSchema string
}

// Policy resolves reported tool names. It is built from trusted configuration,
// never from an event, so a client cannot widen it.
type Policy struct {
	byAlias map[string]Tool
}

// NewPolicy builds the allowlist. Aliases are matched after
// config.NormalizeToolName, so "Run-Tests" and "run_tests" are one tool.
func NewPolicy(tools []config.ProcedureTool) Policy {
	p := Policy{byAlias: map[string]Tool{}}
	for _, t := range tools {
		name := config.NormalizeToolName(t.Name)
		if name == "" || config.PrivilegedTool(name) {
			continue
		}
		tool := Tool{Name: name, Purpose: config.NormalizeToolName(t.Purpose), ParamSchema: config.NormalizeToolName(t.ParamSchema)}
		p.byAlias[name] = tool
		for _, alias := range t.Aliases {
			if a := config.NormalizeToolName(alias); a != "" && !config.PrivilegedTool(a) {
				p.byAlias[a] = tool
			}
		}
	}
	return p
}

// Resolve classifies a reported tool name.
func (p Policy) Resolve(reported string) (Tool, ToolClass) {
	if config.PrivilegedTool(reported) {
		return Tool{}, ToolPrivileged
	}
	if t, ok := p.byAlias[config.NormalizeToolName(reported)]; ok {
		return t, ToolAllowed
	}
	return Tool{}, ToolUnknown
}

// Empty reports whether no tool is allowed. Mining then finds nothing.
func (p Policy) Empty() bool { return len(p.byAlias) == 0 }

// Names returns every normalised name a canonical tool is reported under,
// canonical name first and the rest sorted.
func (p Policy) Names(canonical string) []string {
	out := []string{canonical}
	var rest []string
	for alias, t := range p.byAlias {
		if t.Name == canonical && alias != canonical {
			rest = append(rest, alias)
		}
	}
	slices.Sort(rest)
	return append(out, rest...)
}
