package claims

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Relation is how two claims relate.
type Relation string

// Relations. Only RelConflict is a contradiction.
const (
	RelUnrelated       Relation = "unrelated"
	RelDuplicate       Relation = "duplicate"
	RelVersionChange   Relation = "version-change"
	RelScopedException Relation = "scoped-exception"
	RelConflict        Relation = "conflict"
)

// Resolution of a conflict.
const (
	ResolutionEscalated  = "escalated"
	ResolutionCorrection = "correction-candidate"
)

// Reason codes of a resolution.
const (
	ReasonPrecedence     = "precedence"
	ReasonEqualAuthority = "equal-authority"
	ReasonNoAuthority    = "no-authority"
	ReasonUnknownScope   = "unknown-scope"
	ReasonUnknownTime    = "unknown-time"
)

// Classify says how b relates to a. The result is symmetric. It never looks at
// which claim is newer, and never at rank: authority decides what to do about a
// conflict, not whether two claims conflict.
func Classify(a, b KnowledgeClaim) Relation {
	if a.GroupKey() != b.GroupKey() {
		return RelUnrelated
	}
	if a.Value == b.Value {
		return RelDuplicate
	}
	// Different values. Anything we cannot place is treated as overlapping.
	if a.ScopeUnknown || b.ScopeUnknown || a.TimeUnknown || b.TimeUnknown {
		return RelConflict
	}
	if a.Scope != b.Scope {
		return RelScopedException
	}
	if overlaps(a, b) {
		return RelConflict
	}
	return RelVersionChange
}

// overlaps reports whether two half-open validity intervals share an instant.
// A missing bound is unbounded.
func overlaps(a, b KnowledgeClaim) bool {
	return before(a.ValidFrom, b.ValidUntil) && before(b.ValidFrom, a.ValidUntil)
}

// before reports lo < hi where a nil bound is unbounded.
func before(lo, hi *time.Time) bool {
	if lo == nil || hi == nil {
		return true
	}
	return lo.Before(*hi)
}

// Conflict is one distinct disagreement.
type Conflict struct {
	Signature   string
	IdentityKey string
	Domain      string
	Entity      string
	Predicate   string
	Scope       string
	ClaimIDs    []string
	URIs        []string
	Resolution  string
	Reason      string
	// PreferredClaimID is the authoritative claim of a correction candidate.
	PreferredClaimID string
	// Targets are the items a reviewed correction would change.
	Targets []string
}

// Summary counts what a scan classified, by relation.
type Summary struct {
	Duplicates       int `json:"duplicates"`
	VersionChanges   int `json:"version_changes"`
	ScopedExceptions int `json:"scoped_exceptions"`
	Conflicts        int `json:"conflicts"`
}

// Detect groups claims by identity, classifies each pair and returns the
// distinct conflicts in a stable order. Claims that conflict transitively form
// one conflict. The signature commits to the group and the sorted claim ids,
// which commit to the content, so an unchanged disagreement keeps its signature
// across scans and releases.
func Detect(all []KnowledgeClaim) ([]Conflict, Summary) {
	var sum Summary
	groups := map[string][]int{}
	for i, c := range all {
		groups[c.GroupKey()] = append(groups[c.GroupKey()], i)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []Conflict
	for _, k := range keys {
		idx := groups[k]
		parent := map[int]int{}
		var find func(int) int
		find = func(x int) int {
			if p, ok := parent[x]; ok && p != x {
				parent[x] = find(p)
				return parent[x]
			}
			return x
		}
		inConflict := map[int]bool{}
		for a := range idx {
			for b := a + 1; b < len(idx); b++ {
				switch Classify(all[idx[a]], all[idx[b]]) {
				case RelDuplicate:
					sum.Duplicates++
				case RelVersionChange:
					sum.VersionChanges++
				case RelScopedException:
					sum.ScopedExceptions++
				case RelConflict:
					sum.Conflicts++
					inConflict[idx[a]], inConflict[idx[b]] = true, true
					parent[find(idx[a])] = find(idx[b])
				}
			}
		}
		comps := map[int][]int{}
		for i := range inConflict {
			comps[find(i)] = append(comps[find(i)], i)
		}
		roots := make([]int, 0, len(comps))
		for r := range comps {
			roots = append(roots, r)
		}
		slices.Sort(roots)
		for _, r := range roots {
			members := make([]KnowledgeClaim, 0, len(comps[r]))
			for _, i := range comps[r] {
				members = append(members, all[i])
			}
			out = append(out, resolve(members))
		}
	}
	slices.SortFunc(out, func(a, b Conflict) int { return cmp.Compare(a.Signature, b.Signature) })
	return out, sum
}

// resolve applies the authority table to one conflict.
//
//	any claim with unknown scope or time  -> escalated
//	highest rank is zero                  -> escalated, no authority
//	two values share the highest rank     -> escalated, equal authority
//	one value holds the highest rank      -> correction candidate for the rest
func resolve(members []KnowledgeClaim) Conflict {
	slices.SortFunc(members, func(a, b KnowledgeClaim) int { return cmp.Compare(a.ID, b.ID) })
	first := members[0]
	c := Conflict{IdentityKey: first.IdentityKey(), Domain: first.Domain, Entity: first.Entity, Predicate: first.Predicate, Scope: first.Scope}
	uris := map[string]bool{}
	top := 0
	unknownScope, unknownTime := false, false
	for _, m := range members {
		c.ClaimIDs = append(c.ClaimIDs, m.ID)
		uris[m.URI] = true
		if m.AuthorityRank > top {
			top = m.AuthorityRank
		}
		unknownScope = unknownScope || m.ScopeUnknown
		unknownTime = unknownTime || m.TimeUnknown
	}
	for u := range uris {
		c.URIs = append(c.URIs, u)
	}
	slices.Sort(c.URIs)
	c.Signature = digest("conflict", first.GroupKey(), join(c.ClaimIDs))
	c.Resolution = ResolutionEscalated
	switch {
	case unknownScope:
		c.Reason = ReasonUnknownScope
	case unknownTime:
		c.Reason = ReasonUnknownTime
	case top == 0:
		c.Reason = ReasonNoAuthority
	default:
		values := map[string]bool{}
		var preferred string
		for _, m := range members {
			if m.AuthorityRank == top {
				values[m.Value] = true
				if preferred == "" {
					preferred = m.ID
				}
			}
		}
		if len(values) > 1 {
			c.Reason = ReasonEqualAuthority
			return c
		}
		c.Resolution, c.Reason, c.PreferredClaimID = ResolutionCorrection, ReasonPrecedence, preferred
		var top0 string
		for _, m := range members {
			if m.ID == preferred {
				top0 = m.Value
			}
		}
		targets := map[string]bool{}
		for _, m := range members {
			if m.AuthorityRank < top && m.Value != top0 {
				targets[m.URI] = true
			}
		}
		for t := range targets {
			c.Targets = append(c.Targets, t)
		}
		slices.Sort(c.Targets)
	}
	return c
}

func join(ids []string) string {
	out := ""
	var outSb238 strings.Builder
	for _, id := range ids {
		outSb238.WriteString(id + ",")
	}
	out += outSb238.String()
	return out
}
