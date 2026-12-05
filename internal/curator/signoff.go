package curator

import (
	"path"
	"strings"
)

// SignOffRequired reports whether a proposal must stay on the never-merge
// path. Skills, create-skill and anything that is not a markdown note always
// do. A plain note does not, which is necessary but not sufficient for
// auto-merge.
func SignOffRequired(prop Proposal) bool {
	if prop.Decision == DecisionCreateSkill {
		return true
	}
	for _, e := range prop.Edits {
		if HumanSignOffPath(e.Path, e.New) || HumanSignOffPath(e.Path, e.Old) {
			return true
		}
	}
	for _, p := range prop.TargetPaths {
		if HumanSignOffPath(p, "") {
			return true
		}
	}
	return false
}

// HumanSignOffPath reports whether one path or its body must go to a person.
// It is an allowlist: a markdown note outside skills/ is the only eligible kind.
func HumanSignOffPath(itemPath, content string) bool {
	clean := path.Clean(itemPath)
	if clean == "." || strings.HasPrefix(clean, "../") {
		return true
	}
	if strings.HasPrefix(clean, "skills/") || strings.Contains(clean, "/skills/") {
		return true
	}
	if clean == "SKILL.md" || strings.HasSuffix(clean, "/SKILL.md") {
		return true
	}
	// Allowlist: only a markdown note outside any dot directory (.github,
	// .claude) is eligible. Every other file type or location, such as
	// CODEOWNERS, CI config, a Makefile, a Dockerfile, source code or a script
	// of any extension, needs a person.
	if strings.ToLower(path.Ext(clean)) != ".md" {
		return true
	}
	for _, part := range strings.Split(clean, "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	// Files that instruct agents are code-like even though they are markdown.
	switch strings.ToLower(path.Base(clean)) {
	case "agents.md", "claude.md", "gemini.md", "copilot-instructions.md":
		return true
	}
	if strings.HasPrefix(content, "#!") || strings.Contains(content, "\n#!") {
		return true
	}
	return false
}
