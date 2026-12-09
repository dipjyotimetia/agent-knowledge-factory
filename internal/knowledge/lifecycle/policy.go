package lifecycle

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Defaults of the stale and review policy.
const (
	DefaultReviewLead         = 14 * 24 * time.Hour
	DefaultOrdinaryMaxOverdue = 365 * 24 * time.Hour
	// MaxPatterns and MaxRules bound the configuration.
	MaxPatterns = 32
	MaxRules    = 64
)

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// ClaimPattern is one configured, entity-aware fact shape. The first capture
// group is the value. The subject of the claim is the item's x-akf-entity, or
// Subject when the item names none. A match whose subject is unknown is not
// grouped with anything: it cannot conflict with an unrelated service.
type ClaimPattern struct {
	ID        string `json:"id" yaml:"id"`
	Predicate string `json:"predicate" yaml:"predicate"`
	Pattern   string `json:"pattern" yaml:"pattern"`
	// Domain restricts the pattern to items of this domain. Empty means any.
	Domain  string `json:"domain,omitempty" yaml:"domain"`
	Subject string `json:"subject,omitempty" yaml:"subject"`
	// Normalize is exact (default), lower or upper. Nothing else is folded.
	Normalize string `json:"normalize,omitempty" yaml:"normalize"`
	re        *regexp.Regexp
}

// Regexp returns the compiled pattern. Validate compiles it.
func (p ClaimPattern) Regexp() *regexp.Regexp { return p.re }

// AuthorityRule says that, for a domain and predicate, claims from items that
// cite one of Sources carry Precedence. Precedence is only ever compared
// between claims about the same identity. A source counts only when the
// registry also classifies it as contract or policy, so a rule cannot promote
// a secondary source.
type AuthorityRule struct {
	ID         string   `json:"id" yaml:"id"`
	Domain     string   `json:"domain" yaml:"domain"`
	Predicate  string   `json:"predicate" yaml:"predicate"`
	Sources    []string `json:"sources" yaml:"sources"`
	Precedence int      `json:"precedence" yaml:"precedence"`
}

// OwnerRule maps a path prefix to an owner assigned by the operator.
type OwnerRule struct {
	Prefix string `json:"prefix" yaml:"prefix"`
	Owner  string `json:"owner" yaml:"owner"`
}

// Policy is the workspace's lifecycle and authority policy. The zero value is
// the unconfigured policy: completeness checks are advisory, no source carries
// authority, and stale critical guidance is still denied.
type Policy struct {
	// Configured is true when the operator supplied a lifecycle section. It
	// turns completeness findings for new items from warnings into errors.
	Configured    bool
	DefaultOwner  string
	Owners        []OwnerRule
	ReviewLead    time.Duration
	CriticalTypes []string
	// CriticalGrace is how long after review_due critical guidance is still
	// served. The default is none.
	CriticalGrace time.Duration
	// OrdinaryMaxOverdue is how long ordinary guidance is served with a
	// warning after review_due. It bounds the warning, so staleness is never
	// permanent.
	OrdinaryMaxOverdue time.Duration
	Patterns           []ClaimPattern
	Authority          []AuthorityRule
	// Structured turns on the built-in claim shapes (numeric limits, status
	// and enum values, owners, versions, must and never). Configured patterns
	// still run either way.
	Structured bool
	// GraphStopEntities lists entity names that make no shares-entity edge
	// (ADR 0024): an entity so common that joining on it would relate most
	// of the knowledge, such as a domain-wide "customer". Compared without
	// regard to case.
	GraphStopEntities []string
}

// Lead returns the review lead time.
func (p Policy) Lead() time.Duration {
	if p.ReviewLead <= 0 {
		return DefaultReviewLead
	}
	return p.ReviewLead
}

func (p Policy) maxOverdue() time.Duration {
	if p.OrdinaryMaxOverdue <= 0 {
		return DefaultOrdinaryMaxOverdue
	}
	return p.OrdinaryMaxOverdue
}

// Prepare validates the policy and compiles its patterns. A policy that fails
// must not be used: callers treat the failure as missing policy.
func (p *Policy) Prepare() error {
	if len(p.Patterns) > MaxPatterns || len(p.Authority) > MaxRules {
		return errors.New("lifecycle policy has too many patterns or rules")
	}
	seen := map[string]bool{}
	for i := range p.Patterns {
		c := &p.Patterns[i]
		if !idRE.MatchString(c.ID) || seen["p:"+c.ID] || !PredicateRE.MatchString(c.Predicate) {
			return fmt.Errorf("claim pattern %q needs a unique id and a predicate", c.ID)
		}
		seen["p:"+c.ID] = true
		if c.Subject != "" && !entityRE.MatchString(c.Subject) {
			return fmt.Errorf("claim pattern %s: invalid subject", c.ID)
		}
		switch c.Normalize {
		case "", "exact", "lower", "upper":
		default:
			return fmt.Errorf("claim pattern %s: normalize must be exact, lower or upper", c.ID)
		}
		if len(c.Pattern) > 300 {
			return fmt.Errorf("claim pattern %s: needs a valid expression with one capture group", c.ID)
		}
		re, err := regexp.Compile(c.Pattern)
		if err != nil || re.NumSubexp() < 1 {
			return fmt.Errorf("claim pattern %s: needs a valid expression with one capture group", c.ID)
		}
		c.re = re
	}
	for _, r := range p.Authority {
		if !idRE.MatchString(r.ID) || seen["r:"+r.ID] || len(r.Sources) == 0 || r.Precedence < 1 {
			return fmt.Errorf("authority rule %q needs a unique id, sources and a positive precedence", r.ID)
		}
		seen["r:"+r.ID] = true
		if r.Predicate != "*" && !PredicateRE.MatchString(r.Predicate) {
			return fmt.Errorf("authority rule %s: invalid predicate", r.ID)
		}
		for _, s := range r.Sources {
			if !idRE.MatchString(s) {
				return fmt.Errorf("authority rule %s: invalid source id", r.ID)
			}
		}
	}
	if len(p.GraphStopEntities) > MaxPatterns*2 {
		return errors.New("lifecycle policy has too many graph stop entities")
	}
	for _, e := range p.GraphStopEntities {
		if !entityRE.MatchString(e) {
			return fmt.Errorf("graph stop entity %q is invalid", e)
		}
	}
	for _, o := range p.Owners {
		if o.Prefix == "" || strings.HasPrefix(o.Prefix, "/") || strings.Contains(o.Prefix, "..") || !tokenRE.MatchString(o.Owner) {
			return fmt.Errorf("owner rule %q is invalid", o.Prefix)
		}
	}
	if p.DefaultOwner != "" && !tokenRE.MatchString(p.DefaultOwner) {
		return errors.New("default_owner is invalid")
	}
	return nil
}

// Version is a digest of everything that decides lifecycle and authority. It
// is recorded on claims, conflicts and events, so a decision can be explained
// against the policy that made it.
func (p Policy) Version() string {
	owners := append([]OwnerRule(nil), p.Owners...)
	slices.SortFunc(owners, func(a, b OwnerRule) int { return cmp.Compare(a.Prefix, b.Prefix) })
	rules := append([]AuthorityRule(nil), p.Authority...)
	for i := range rules {
		rules[i].Sources = append([]string(nil), rules[i].Sources...)
		slices.Sort(rules[i].Sources)
	}
	slices.SortFunc(rules, func(a, b AuthorityRule) int { return cmp.Compare(a.ID, b.ID) })
	pats := append([]ClaimPattern(nil), p.Patterns...)
	slices.SortFunc(pats, func(a, b ClaimPattern) int { return cmp.Compare(a.ID, b.ID) })
	types := append([]string(nil), p.CriticalTypes...)
	slices.Sort(types)
	// cannot fail: the value holds only strings, ints, bools and durations.
	raw, _ := json.Marshal(struct {
		C   bool
		O   string
		OR  []OwnerRule
		L   time.Duration
		T   []string
		G   time.Duration
		M   time.Duration
		P   []ClaimPattern
		A   []AuthorityRule
		S   bool
		Ver int
	}{p.Configured, p.DefaultOwner, owners, p.Lead(), types, p.CriticalGrace, p.maxOverdue(), pats, rules, p.Structured, 1})
	if len(p.GraphStopEntities) > 0 {
		// Only a configured stop-list joins the version, so every policy
		// without one keeps the version it had.
		stop := make([]string, 0, len(p.GraphStopEntities))
		for _, e := range p.GraphStopEntities {
			stop = append(stop, strings.ToLower(e))
		}
		slices.Sort(stop)
		extra, _ := json.Marshal(slices.Compact(stop))
		raw = append(append(raw, "\ngraph-stop:"...), extra...)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// OwnerFor resolves an item's owner: the document's own statement first, then
// the operator's path rule, then the default. Empty means no owner.
func (p Policy) OwnerFor(m Metadata, path string) string {
	if m.Owner != "" {
		return m.Owner
	}
	best, owner := -1, ""
	for _, o := range p.Owners {
		if strings.HasPrefix(path, o.Prefix) && len(o.Prefix) > best {
			best, owner = len(o.Prefix), o.Owner
		}
	}
	if owner != "" {
		return owner
	}
	return p.DefaultOwner
}

// IsCritical reports whether stale guidance of this type must be denied rather
// than flagged. A document can raise its own criticality and never lower it.
func (p Policy) IsCritical(itemType, conceptType string, m Metadata) bool {
	if m.Criticality == Critical || itemType == "data-access" {
		return true
	}
	for _, t := range p.CriticalTypes {
		if t == itemType || t == conceptType {
			return true
		}
	}
	return false
}

// Rule returns the highest precedence rule that covers the domain and
// predicate and names one of the cited sources.
func (p Policy) Rule(domain, predicate string, sources []string) (AuthorityRule, bool) {
	var best AuthorityRule
	found := false
	for _, r := range p.Authority {
		if r.Domain != domain || (r.Predicate != "*" && r.Predicate != predicate) {
			continue
		}
		for _, s := range sources {
			for _, rs := range r.Sources {
				if s == rs && (!found || r.Precedence > best.Precedence) {
					best, found = r, true
				}
			}
		}
	}
	return best, found
}
