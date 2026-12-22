package lifecycle

import (
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

// Stored is the lifecycle block written under an item's metadata at index
// time. The database function knowledge_lifecycle_ok reads serve_from,
// serve_until and scope from it on every read. The block is derived from
// Git content and the policy, so rebuilding an index reproduces it.
type Stored struct {
	Version       int      `json:"v"`
	URI           string   `json:"uri"`
	StableID      string   `json:"id,omitempty"`
	Domain        string   `json:"domain,omitempty"`
	Entity        string   `json:"entity,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	Scope         string   `json:"scope"`
	ValidFrom     string   `json:"valid_from,omitempty"`
	ValidUntil    string   `json:"valid_until,omitempty"`
	ReviewDue     string   `json:"review_due,omitempty"`
	LastReviewed  string   `json:"last_reviewed,omitempty"`
	Supersedes    []string `json:"supersedes,omitempty"`
	Criticality   string   `json:"criticality"`
	PolicyVersion string   `json:"policy_version"`
	// Complete is false for an item without metadata. Missing names what it lacks.
	Complete bool     `json:"complete"`
	Missing  []string `json:"missing,omitempty"`
	// ServeFrom and ServeUntil bound when the item is served.
	ServeFrom  string `json:"serve_from,omitempty"`
	ServeUntil string `json:"serve_until,omitempty"`
	// Claims are the author's declared claims, kept so a scan can rebuild
	// claims without the frontmatter. Problems are malformed statements.
	Claims   []StoredClaim `json:"claims,omitempty"`
	Problems []string      `json:"problems,omitempty"`
}

// StoredClaim is a declared claim as stored.
type StoredClaim struct {
	Subject    string `json:"subject,omitempty"`
	Predicate  string `json:"predicate"`
	Value      string `json:"value"`
	Scope      string `json:"scope,omitempty"`
	ValidFrom  string `json:"valid_from,omitempty"`
	ValidUntil string `json:"valid_until,omitempty"`
	Quote      string `json:"quote"`
}

// Metadata rebuilds the item's metadata from the stored block.
func (s Stored) Metadata() Metadata {
	m := Metadata{URI: s.URI, StableID: s.StableID, Domain: s.Domain, Entity: s.Entity, Owner: s.Owner, Scope: s.Scope,
		Supersedes: s.Supersedes, Criticality: s.Criticality, Problems: s.Problems, Present: true}
	parse := func(v string) *time.Time {
		if v == "" {
			return nil
		}
		if t, ok := ParseTime(v); ok {
			return &t
		}
		return nil
	}
	m.ValidFrom, m.ValidUntil, m.ReviewDue, m.LastReviewed = parse(s.ValidFrom), parse(s.ValidUntil), parse(s.ReviewDue), parse(s.LastReviewed)
	for _, c := range s.Claims {
		m.Claims = append(m.Claims, DeclaredClaim{Subject: c.Subject, Predicate: c.Predicate, Value: c.Value, Scope: c.Scope,
			ValidFrom: parse(c.ValidFrom), ValidUntil: parse(c.ValidUntil), Quote: c.Quote})
	}
	return m
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// BuildStored computes the lifecycle block of one concept.
func BuildStored(c okf.Concept, m Metadata, itemType string, pol Policy) Stored {
	s := Stored{Version: 1, URI: m.URI, StableID: m.StableID, Domain: m.Domain, Entity: m.Entity, Owner: pol.OwnerFor(m, c.Path),
		Scope: m.Scope, ValidFrom: stamp(m.ValidFrom), ValidUntil: stamp(m.ValidUntil), ReviewDue: stamp(m.ReviewDue),
		LastReviewed: stamp(m.LastReviewed), Supersedes: m.Supersedes, Criticality: Standard, PolicyVersion: pol.Version()}
	if pol.IsCritical(itemType, c.Type, m) {
		s.Criticality = Critical
	}
	s.Problems = m.Problems
	for _, c := range m.Claims {
		s.Claims = append(s.Claims, StoredClaim{Subject: c.Subject, Predicate: c.Predicate, Value: c.Value, Scope: c.Scope,
			ValidFrom: stamp(c.ValidFrom), ValidUntil: stamp(c.ValidUntil), Quote: c.Quote})
	}
	for _, p := range m.Problems {
		if !strings.HasPrefix(p, "invalid-claim") && p != "too-many-claims" {
			// A malformed statement about scope, validity or review is never
			// read as permission.
			s.Scope = ScopeUnknown
		}
	}
	if s.Owner == "" {
		s.Missing = append(s.Missing, "owner")
	}
	if m.ReviewDue == nil {
		s.Missing = append(s.Missing, "review_due")
	}
	if m.Entity == "" {
		s.Missing = append(s.Missing, "entity")
	}
	s.Complete = len(s.Missing) == 0
	s.ServeFrom = stamp(m.ValidFrom)
	until := m.ValidUntil
	// A data-access page already expires on its contract review window.
	if m.ReviewDue != nil && itemType != "data-access" {
		stale := StaleAt(*m.ReviewDue)
		if s.Criticality == Critical {
			stale = stale.Add(pol.CriticalGrace)
		} else {
			stale = stale.Add(pol.maxOverdue())
		}
		if until == nil || stale.Before(*until) {
			until = &stale
		}
	}
	s.ServeUntil = stamp(until)
	return s
}

// StaleAt is the first instant an item with this review_due is overdue. A date
// is due until the end of that day, matching the data-access contracts.
func StaleAt(due time.Time) time.Time { return due.UTC().Add(24 * time.Hour) }

// ReviewOverdue reports whether the item is past its review date at now.
func ReviewOverdue(reviewDue string, now time.Time) bool {
	ts, ok := ParseTime(reviewDue)
	return ok && !now.Before(StaleAt(ts))
}

// ReviewSoon reports whether review_due falls within the lead time.
func ReviewSoon(due time.Time, now time.Time, lead time.Duration) bool {
	return !now.Before(due.Add(-lead))
}
