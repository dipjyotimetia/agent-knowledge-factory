package akfsource

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// TagACLUnknown hides an object whose ACL could not be mapped. Callers must
// not be granted this tag. An enforced source stores it when the provider
// returns no usable principal, so an empty tag set is never treated as
// "everyone in the workspace".
const TagACLUnknown = "acl:unknown"

// MaxAuthzTags is the most principals stored on one object. A larger set is
// stored as [TagACLUnknown] so a truncated list cannot widen access.
const MaxAuthzTags = 32

var tagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:@/-]{0,127}$`)

// NormalizeTags lowercases, dedupes and sorts provider principals. Invalid
// tags are dropped. A set larger than [MaxAuthzTags] becomes [TagACLUnknown].
// Nil and empty input both return an empty slice.
func NormalizeTags(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if !tagPattern.MatchString(tag) {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	slices.Sort(out)
	if len(out) > MaxAuthzTags {
		return []string{TagACLUnknown}
	}
	return out
}

// ValidateCallerTags accepts the tags a token may present. [TagACLUnknown]
// is refused so a token cannot grant itself the fail-closed tag.
func ValidateCallerTags(tags []string) error {
	for _, raw := range tags {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if tag == TagACLUnknown || !tagPattern.MatchString(tag) {
			return fmt.Errorf("authz tag %q is not a workspace-relative principal", raw)
		}
	}
	return nil
}
