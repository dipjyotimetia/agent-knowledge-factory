package skills

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// ProcedureTag marks a skill that procedure mining generated.
const ProcedureTag = "procedure-mining"

// requiredSections are the body headings of a mined procedure, in order. The
// description carries the use conditions, the frontmatter carries owner, review
// date and source links.
var requiredSections = []string{
	"prerequisites and access",
	"steps",
	"expected outputs and checks",
	"failure and abort conditions",
	"safety constraints",
}

var (
	headingLine  = regexp.MustCompile(`(?m)^##\s+(.+?)\s*$`)
	numberedLine = regexp.MustCompile(`(?m)^(\d{1,2})\.\s+\S`)
	uuidLike     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	ipLike       = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
	longNumber   = regexp.MustCompile(`\b\d{9,}\b`)
	placeholder  = regexp.MustCompile(`<[a-z][a-z0-9_-]{0,40}>`)
)

// IsProcedureSkill reports whether a skill declares itself mined.
func IsProcedureSkill(s *Skill) bool {
	return slices.Contains(frontStrings(s.Front["tags"]), ProcedureTag)
}

func frontStrings(v any) []string {
	var out []string
	switch t := v.(type) {
	case []any:
		for _, e := range t {
			if str, ok := e.(string); ok {
				out = append(out, strings.TrimSpace(str))
			}
		}
	case string:
		for e := range strings.SplitSeq(t, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	}
	return out
}

// ValidateProcedure checks a skill that procedure mining generated, on top of
// the ordinary loader checks. It never executes anything. A mined skill must
// carry its use conditions, prerequisites and access, ordered steps, expected
// outputs, abort conditions, safety constraints, source links and an owner and
// review date. It must not carry a script, an asset, a code block, a permission
// grant, a secret or a real payload value: examples are placeholders such as
// <event-id>.
func ValidateProcedure(s *Skill) []Diagnostic {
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
		fail("a mined procedure has no scripts, assets or reference files")
	}
	if strings.TrimSpace(s.AllowedTools) != "" {
		fail("a mined procedure must not grant tool permissions")
	}
	if !strings.Contains(strings.ToLower(s.Description), "use when") {
		fail("description must state when to use the skill")
	}
	if !IsProcedureSkill(s) {
		fail("tags must include %s", ProcedureTag)
	}
	if owner, _ := s.Front["owner"].(string); strings.TrimSpace(owner) == "" {
		fail("owner is required")
	}
	if review := fmt.Sprint(s.Front["review_by"]); review == "" || review == "<nil>" {
		fail("review_by is required")
	} else if _, err := time.Parse("2006-01-02", review[:min(len(review), 10)]); err != nil {
		fail("review_by must be a date")
	}
	if len(frontSources(s.Front["sources"])) == 0 {
		fail("at least one source link is required")
	}
	headings := map[string]bool{}
	for _, m := range headingLine.FindAllStringSubmatch(s.Body, -1) {
		headings[strings.ToLower(strings.TrimSpace(m[1]))] = true
	}
	for _, want := range requiredSections {
		if !headings[want] {
			fail("missing section %q", want)
		}
	}
	steps := stepsSection(s.Body)
	next := 1
	for _, m := range numberedLine.FindAllStringSubmatch(steps, -1) {
		if m[1] != strconv.Itoa(next) {
			fail("steps must be numbered consecutively from 1")
			break
		}
		next++
	}
	if next == 1 {
		fail("the steps section needs numbered steps")
	}
	body := s.Body
	if strings.Contains(body, "```") || strings.Contains(body, "~~~") {
		fail("a mined procedure has no code blocks")
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#!") {
			fail("a mined procedure has no script")
		}
	}
	text := placeholder.ReplaceAllString(s.Body+"\n"+s.Description, "")
	switch {
	case len(policy.ScanSecrets("skill", text)) > 0:
		fail("text matches a secret pattern")
	case uuidLike.MatchString(text), policy.EmailRE.MatchString(text), ipLike.MatchString(text), longNumber.MatchString(text):
		fail("text holds a real value such as an identifier, address or number. Use a <placeholder>")
	}
	return out
}

func frontSources(v any) []string {
	var out []string
	if list, ok := v.([]any); ok {
		for _, e := range list {
			switch t := e.(type) {
			case string:
				out = append(out, t)
			case map[string]any:
				if r, ok := t["resource"].(string); ok {
					out = append(out, r)
				}
			}
		}
	}
	return out
}

// stepsSection returns the text under the "Steps" heading up to the next one.
func stepsSection(body string) string {
	lower := strings.ToLower(body)
	i := strings.Index(lower, "\n## steps")
	if i < 0 {
		return ""
	}
	rest := body[i+1:]
	if nl := strings.Index(rest, "\n"); nl >= 0 {
		rest = rest[nl+1:]
	}
	if next := strings.Index(rest, "\n## "); next >= 0 {
		rest = rest[:next]
	}
	return rest
}

// SourceResources returns the resources a skill's frontmatter `sources` cites,
// in the form the source registry resolves: a "?revision=" pin that procedure
// mining appends is dropped, so the citation names the source object itself.
// The release gate checks these resources, and the index stores them as the
// item's sources so revocation and erasure reach the skill like a concept.
func SourceResources(s *Skill) []string {
	if s == nil {
		return nil
	}
	return resourcesIn(s.Front)
}

// CitedIn is SourceResources for the text of a SKILL.md that is not on disk.
func CitedIn(text string) []string {
	fm, _, has := splitFrontmatter(text)
	if !has {
		return nil
	}
	meta, _ := parseFrontmatter(fm)
	return resourcesIn(meta)
}

func resourcesIn(front map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range frontSources(front["sources"]) {
		r = strings.TrimSpace(r)
		if i := strings.Index(r, "?revision="); i >= 0 {
			r = r[:i]
		}
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out
}
