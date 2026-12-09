package skills

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// StandardWorkName is the name, and directory, of the workspace's standard
// work skill (ADR 0025): skills/standard-work/SKILL.md, a short list of rules
// every agent of the workspace may load with knowledge.context. It is still a
// skill: human-signed, never auto-merged (ADR 0009), and served as untrusted
// reference data like any other item.
const StandardWorkName = "standard-work"

// Standard work limits. The skill can be sent with every context bundle, so it
// is capped hard: the reference design caps rule count at 10.
const (
	StandardWorkMaxRules = 10
	StandardWorkMaxBytes = 1536
)

var listItem = regexp.MustCompile(`(?m)^\s{0,3}(?:[-*+]|\d{1,3}[.)])\s+\S`)

// IsStandardWork reports whether s is the standard work skill.
func IsStandardWork(s *Skill) bool { return s != nil && s.Name == StandardWorkName }

// ValidateStandardWork checks the standard work skill on top of the loader
// checks: no scripts, assets or reference files, no tool grant, no code
// block, at most StandardWorkMaxRules list items, a body of at most
// StandardWorkMaxBytes and no secret. It never executes anything.
func ValidateStandardWork(s *Skill) []Diagnostic {
	var out []Diagnostic
	fail := func(format string, args ...any) {
		out = append(out, Diagnostic{Path: "SKILL.md", Severity: SeverityError, Message: fmt.Sprintf(format, args...)})
	}
	if s == nil {
		return []Diagnostic{{Path: "SKILL.md", Severity: SeverityError, Message: "skill is missing"}}
	}
	for _, d := range s.Diagnostics {
		if d.Severity == SeverityError {
			out = append(out, d)
		}
	}
	if len(s.Scripts) > 0 || len(s.Assets) > 0 || len(s.References) > 0 {
		fail("standard work has no scripts, assets or reference files")
	}
	if strings.TrimSpace(s.AllowedTools) != "" {
		fail("standard work must not grant tool permissions")
	}
	if strings.Contains(s.Body, "```") || strings.Contains(s.Body, "~~~") {
		fail("standard work has no code blocks")
	}
	if n := len(s.Body); n > StandardWorkMaxBytes {
		fail("body is %d bytes, at most %d", n, StandardWorkMaxBytes)
	}
	if n := len(listItem.FindAllString(s.Body, -1)); n > StandardWorkMaxRules {
		fail("%d rules, at most %d", n, StandardWorkMaxRules)
	}
	if len(policy.ScanSecrets("skill", s.Body+"\n"+s.Description)) > 0 {
		fail("text matches a secret pattern")
	}
	return out
}
