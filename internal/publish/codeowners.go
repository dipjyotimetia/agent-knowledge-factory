package publish

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
)

// codeOwnerProbes are the paths the startup check uses. Skill and script paths
// must have a human owner. A plain knowledge page must not, or auto-merge
// would wait for a review it is not supposed to need. A blanket `*` rule fails
// this check on purpose.
var codeOwnerProbes = []struct {
	path  string
	owned bool
}{
	{"skills/example/SKILL.md", true},
	{"skills/example/scripts/run.sh", true},
	{"events/note.md", false},
}

func (g *GitHub) verifyCodeOwners(ctx context.Context) error {
	branch, err := g.branch()
	if err != nil {
		return err
	}
	var text string
	var found bool
	for _, loc := range []string{"CODEOWNERS", ".github/CODEOWNERS", "docs/CODEOWNERS"} {
		body, status, err := g.fileAt(ctx, loc, branch)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return withStatus(fmt.Errorf("%w: CODEOWNERS status %d", ErrUnprotected, status), http.MethodGet, status)
		}
		text, found = body, true
		break
	}
	if !found {
		return fmt.Errorf("%w: CODEOWNERS is missing", ErrUnprotected)
	}
	rules := parseCodeOwners(text)
	for _, probe := range codeOwnerProbes {
		owners := winningOwners(rules, probe.path)
		if probe.owned && len(owners) == 0 {
			return fmt.Errorf("%w: CODEOWNERS does not cover %s", ErrUnprotected, probe.path)
		}
		if !probe.owned && len(owners) > 0 {
			return fmt.Errorf("%w: CODEOWNERS covers %s, so non-skill auto-merge would wait for a review", ErrUnprotected, probe.path)
		}
	}
	return nil
}

func (g *GitHub) fileAt(ctx context.Context, itemPath, ref string) (string, int, error) {
	raw, status, err := g.requestRaw(ctx, http.MethodGet, g.repoPath("/contents/"+itemPath+"?ref="+ref), nil)
	if err != nil || status != http.StatusOK {
		return "", status, err
	}
	var body struct {
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", status, err
	}
	if body.Encoding != "base64" {
		return "", status, fmt.Errorf("%w: CODEOWNERS encoding", ErrUnprotected)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body.Content, "\n", ""))
	if err != nil {
		return "", status, fmt.Errorf("%w: CODEOWNERS", ErrUnprotected)
	}
	if len(decoded) > 64<<10 {
		return "", status, fmt.Errorf("%w: CODEOWNERS is too large", ErrUnprotected)
	}
	return string(decoded), status, nil
}

type ownerRule struct {
	pattern string
	owners  []string
}

func parseCodeOwners(text string) []ownerRule {
	var out []ownerRule
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		out = append(out, ownerRule{pattern: fields[0], owners: fields[1:]})
	}
	return out
}

func winningOwners(rules []ownerRule, itemPath string) []string {
	var owners []string
	for _, rule := range rules {
		if codeOwnerMatch(rule.pattern, itemPath) {
			owners = rule.owners
		}
	}
	return owners
}

// codeOwnerMatch is the subset of GitHub CODEOWNERS patterns the startup check
// needs: a leading slash anchors at the root, a trailing slash matches a
// directory and its children, `*` stays inside one segment and `**` crosses
// segments. The last matching rule wins, which the caller applies.
func codeOwnerMatch(pattern, itemPath string) bool {
	pattern = strings.TrimSpace(pattern)
	itemPath = path.Clean(itemPath)
	if pattern == "" || itemPath == "." {
		return false
	}
	anchored := strings.HasPrefix(pattern, "/")
	pattern = strings.TrimPrefix(pattern, "/")
	dir := strings.HasSuffix(pattern, "/")
	pattern = strings.TrimSuffix(pattern, "/")
	if pattern == "" {
		return false
	}
	if !anchored && !strings.Contains(pattern, "/") {
		// A pattern without a slash matches that name in any directory.
		base := path.Base(itemPath)
		return globMatch(pattern, base) || (dir && strings.Contains("/"+itemPath+"/", "/"+pattern+"/"))
	}
	if dir {
		return itemPath == pattern || strings.HasPrefix(itemPath, pattern+"/")
	}
	return globMatch(pattern, itemPath)
}

func globMatch(pattern, value string) bool {
	return globParts(strings.Split(pattern, "/"), strings.Split(value, "/"))
}

func globParts(pattern, value []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			if globParts(pattern[1:], value) {
				return true
			}
			if len(value) == 0 {
				return false
			}
			value = value[1:]
			continue
		}
		if len(value) == 0 {
			return false
		}
		if !segmentMatch(pattern[0], value[0]) {
			return false
		}
		pattern, value = pattern[1:], value[1:]
	}
	return len(value) == 0
}

func segmentMatch(pattern, value string) bool {
	for len(pattern) > 0 {
		if pattern[0] == '*' {
			pattern = pattern[1:]
			if pattern == "" {
				return true
			}
			for i := 0; i <= len(value); i++ {
				if segmentMatch(pattern, value[i:]) {
					return true
				}
			}
			return false
		}
		if len(value) == 0 || pattern[0] != value[0] {
			return false
		}
		pattern, value = pattern[1:], value[1:]
	}
	return value == ""
}
