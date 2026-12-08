package claims

import "github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"

// builtin is the structured claim shapes. They run only when the policy asks
// for them, so a workspace that configured "deduplicate by" and "status is"
// keeps today's claims until it opts in.
var builtin = mustPreparePatterns()

// mustPreparePatterns compiles the built-in shapes. They are constants, so a
// failure is a programming error and panics at package initialization.
func mustPreparePatterns() []lifecycle.ClaimPattern {
	pol := lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{
		{ID: "numeric-limit", Predicate: "numeric-limit", Pattern: `(?i)\b(?:at most|no more than|maximum of|limit of|up to)\s+(\d+(?:\.\d+)?)`},
		{ID: "status-value", Predicate: "status", Pattern: "(?i)\\bstatus is\\s+`([A-Za-z0-9_-]+)`", Normalize: "lower"},
		{ID: "enum-value", Predicate: "enum", Pattern: "(?i)\\b(?:one of|allowed values)\\s+`([A-Za-z0-9_, |-]+)`", Normalize: "lower"},
		{ID: "owner-value", Predicate: "owner", Pattern: "(?i)\\b(?:owner is|owned by)\\s+`([A-Za-z0-9_-]+)`"},
		{ID: "version-value", Predicate: "version", Pattern: "(?i)\\bversion\\s+(?:is\\s+)?`(v?[0-9]+(?:\\.[0-9]+){0,3})`"},
		{ID: "must-rule", Predicate: "must", Pattern: `(?i)\bmust\s+([a-z0-9][a-z0-9 _-]{0,60})`, Normalize: "lower"},
		{ID: "never-rule", Predicate: "never", Pattern: `(?i)\b(?:never|must not)\s+([a-z0-9][a-z0-9 _-]{0,60})`, Normalize: "lower"},
	}}
	if err := pol.Prepare(); err != nil {
		panic("structured claim patterns: " + err.Error())
	}
	return pol.Patterns
}

func builtinPatterns() []lifecycle.ClaimPattern { return builtin }
