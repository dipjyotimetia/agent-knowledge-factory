package curator

import (
	"path"
	"strings"
)

// Script extensions and paths that always need a person. The list is the
// allowlist's complement: anything here is never auto-merged.
var scriptExt = map[string]bool{
	".sh": true, ".bash": true, ".py": true, ".rb": true, ".pl": true,
	".ps1": true, ".php": true, ".bat": true, ".cmd": true, ".js": true,
}

// SignOffRequired reports whether a proposal must stay on the never-merge
// path. Skills, scripts and create-skill always do. Other memory does not,
// which is necessary but not sufficient for auto-merge.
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

// HumanSignOffPath reports whether one path or its body is a skill or a script.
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
	if strings.HasPrefix(clean, "scripts/") || strings.Contains(clean, "/scripts/") {
		return true
	}
	if scriptExt[strings.ToLower(path.Ext(clean))] {
		return true
	}
	if strings.HasPrefix(content, "#!") || strings.Contains(content, "\n#!") {
		return true
	}
	return false
}
