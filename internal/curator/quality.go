package curator

import (
	"strings"
	"unicode/utf8"
)

// DefaultMinCreateBytes is the smallest new file the curator will open a pull
// request for. A shorter create is low-value and becomes no-change. Updates
// that correct an existing fact are not subject to this floor. The floor is
// below a one-paragraph page so a real proposal still reaches the other gates.
const DefaultMinCreateBytes = 40

// Screen is the curator's refusal to hoard. A create whose body is already in
// the tree, or is below the size floor, becomes no-change with a stable reason.
// Retire is not screened out: retiring low-value knowledge is the point.
//
// A proposal that touches the standard work skill is forced to high risk
// whatever its decision: that skill can be sent with every context bundle, so
// it is the highest-value injection target in the repository (ADR 0025).
func Screen(files map[string]string, prop Proposal, minCreateBytes int) Proposal {
	if TouchesStandardWork(prop) {
		prop.Risk = "high"
	}
	if prop.Decision != DecisionUpdate && prop.Decision != DecisionCreateSkill {
		return prop
	}
	if minCreateBytes <= 0 {
		minCreateBytes = DefaultMinCreateBytes
	}
	if noop(prop) {
		return noChange(prop, ReasonNoChange, "change is empty")
	}
	if alreadyRepresented(files, prop) {
		return noChange(prop, ReasonDuplicate, "evidence is already in the tree")
	}
	if createsOnly(prop) && addedBytes(prop) < minCreateBytes {
		return noChange(prop, ReasonLowValue, "change is below the value threshold")
	}
	return prop
}

// StandardWorkDir is the directory of the standard work skill (ADR 0025).
const StandardWorkDir = "skills/standard-work/"

// TouchesStandardWork reports whether a proposal edits or targets a file of
// the standard work skill.
func TouchesStandardWork(prop Proposal) bool {
	for _, e := range prop.Edits {
		if strings.HasPrefix(strings.TrimPrefix(e.Path, "./"), StandardWorkDir) {
			return true
		}
	}
	for _, p := range prop.TargetPaths {
		if strings.HasPrefix(strings.TrimPrefix(p, "./"), StandardWorkDir) {
			return true
		}
	}
	return false
}

func noChange(prop Proposal, reason, detail string) Proposal {
	out := prop
	out.Decision = DecisionNoChange
	out.Edits = nil
	out.Claims = nil
	out.TargetPaths = nil
	note := reason
	if detail != "" {
		note = reason + ":" + detail
	}
	out.Conflicts = append([]string{note}, prop.Conflicts...)
	return out
}

func noop(prop Proposal) bool {
	if len(prop.Edits) == 0 {
		return true
	}
	for _, e := range prop.Edits {
		if strings.TrimSpace(e.New) != strings.TrimSpace(e.Old) {
			return false
		}
	}
	return true
}

func createsOnly(prop Proposal) bool {
	if len(prop.Edits) == 0 {
		return false
	}
	for _, e := range prop.Edits {
		if e.Old != "" {
			return false
		}
	}
	return true
}

func addedBytes(prop Proposal) int {
	n := 0
	for _, e := range prop.Edits {
		n += utf8.RuneCountInString(e.New)
	}
	return n
}

// alreadyRepresented is true when a create's full body is already contained in
// another file, or an update does not change the pinned file.
func alreadyRepresented(files map[string]string, prop Proposal) bool {
	if files == nil {
		return false
	}
	created := 0
	contained := 0
	for _, e := range prop.Edits {
		body := strings.TrimSpace(e.New)
		if have, ok := files[e.Path]; ok && strings.TrimSpace(have) == body {
			return true
		}
		if e.Old != "" {
			continue
		}
		created++
		for p, have := range files {
			if p == e.Path || body == "" {
				continue
			}
			if strings.Contains(have, body) {
				contained++
				break
			}
		}
	}
	return created > 0 && contained == created
}
