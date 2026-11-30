package lifecycle

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

// Namespaced OKF extension keys. They are optional, so an OKF v0.3 bundle that
// does not use them is unchanged.
const (
	KeyID          = "x-akf-id"
	KeyOwner       = "x-akf-owner"
	KeyDomain      = "x-akf-domain"
	KeyEntity      = "x-akf-entity"
	KeyScope       = "x-akf-scope"
	KeyValidFrom   = "x-akf-valid-from"
	KeyValidUntil  = "x-akf-valid-until"
	KeyReviewDue   = "x-akf-review-due"
	KeySupersedes  = "x-akf-supersedes"
	KeyCriticality = "x-akf-criticality"
	KeyClaims      = "x-akf-claims"
)

// ScopeWorkspace is the only scope retrieval serves. A narrower scope is
// metadata for a future item ACL and is never served workspace-wide.
const ScopeWorkspace = "workspace"

// ScopeUnknown replaces a scope that does not parse. It is never served.
const ScopeUnknown = "unknown"

// Criticality values.
const (
	Critical = "critical"
	Standard = "standard"
)

var (
	scopeRE  = regexp.MustCompile(`^(workspace|(team|project|service|user):[a-z0-9][a-z0-9._-]{0,62})$`)
	tokenRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	entityRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,255}$`)
)

// DeclaredClaim is a claim an author states in x-akf-claims. The quote must
// appear in the item text: that is checked by the claim extractor, which also
// assigns the authority. Nothing here is trusted.
type DeclaredClaim struct {
	Subject    string
	Predicate  string
	Value      string
	Scope      string
	ValidFrom  *time.Time
	ValidUntil *time.Time
	Quote      string
}

// Metadata is what an item says about its own lifecycle. Every field is an
// author's statement. Server-assigned facts (source links, classification,
// authority) live in the registry and in claims.
type Metadata struct {
	URI        string
	StableID   string
	Domain     string
	Entity     string
	Owner      string
	Scope      string
	ValidFrom  *time.Time
	ValidUntil *time.Time
	// LastReviewed is the newest human verification event. It is never the time
	// an item was indexed.
	LastReviewed *time.Time
	ReviewDue    *time.Time
	Supersedes   []string
	Criticality  string
	Claims       []DeclaredClaim
	// Problems are malformed statements, as stable codes.
	Problems []string
	// Present is true when the item uses any lifecycle field.
	Present bool
}

// FromConcept reads the lifecycle metadata of a concept. uri is its stable URI.
func FromConcept(c okf.Concept, uri string) Metadata {
	m := Metadata{URI: uri, Scope: ScopeWorkspace}
	problem := func(code string) { m.Problems = append(m.Problems, code) }
	ext := c.Extensions
	if _, ok := ext[KeyOwner]; ok {
		m.Present = true
	}
	for key := range ext {
		if strings.HasPrefix(key, "x-akf-") && key != KeyOwner {
			m.Present = true
		}
	}
	m.Owner = scalar(ext[KeyOwner])
	if m.Owner != "" && !tokenRE.MatchString(m.Owner) {
		problem("invalid-owner")
		m.Owner = ""
	}
	m.StableID = scalar(ext[KeyID])
	if m.StableID != "" && !tokenRE.MatchString(m.StableID) {
		problem("invalid-id")
		m.StableID = ""
	}
	m.Domain = scalar(ext[KeyDomain])
	if m.Domain != "" && !tokenRE.MatchString(m.Domain) {
		problem("invalid-domain")
		m.Domain = ""
	}
	m.Entity = scalar(ext[KeyEntity])
	if m.Entity != "" && !entityRE.MatchString(m.Entity) {
		problem("invalid-entity")
		m.Entity = ""
	}
	if raw, ok := ext[KeyScope]; ok {
		m.Scope = scalar(raw)
		if !scopeRE.MatchString(m.Scope) {
			problem("invalid-scope")
			m.Scope = ScopeUnknown
		}
	}
	m.ValidFrom = readTime(ext, KeyValidFrom, "invalid-valid-from", problem)
	m.ValidUntil = readTime(ext, KeyValidUntil, "invalid-valid-until", problem)
	m.ReviewDue = readTime(ext, KeyReviewDue, "invalid-review-due", problem)
	if m.ValidFrom != nil && m.ValidUntil != nil && !m.ValidUntil.After(*m.ValidFrom) {
		problem("invalid-interval")
	}
	for _, ref := range asStrings(ext[KeySupersedes]) {
		m.Supersedes = append(m.Supersedes, ref)
	}
	switch scalar(ext[KeyCriticality]) {
	case "", Standard:
	case Critical:
		m.Criticality = Critical
	default:
		problem("invalid-criticality")
	}
	m.Claims = readClaims(ext[KeyClaims], problem)
	m.LastReviewed = LastHumanReview(c)
	return m
}

// LastHumanReview is the newest human verification event that is not older than
// the item's generation. Indexing, machine confirmation and curator edits do
// not count.
func LastHumanReview(c okf.Concept) *time.Time {
	var latest time.Time
	for _, event := range c.Verified {
		if !event.At.Valid || !strings.HasPrefix(event.By, "human:") {
			continue
		}
		if c.Generated != nil && c.Generated.At.Valid && event.At.Time.Before(c.Generated.At.Time) {
			continue
		}
		if event.At.Time.After(latest) {
			latest = event.At.Time
		}
	}
	if latest.IsZero() {
		return nil
	}
	latest = latest.UTC()
	return &latest
}

// ParseTime reads an RFC 3339 instant or a YYYY-MM-DD date, as UTC.
func ParseTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), true
	case string:
		if ts, err := time.Parse(time.RFC3339, t); err == nil {
			return ts.UTC(), true
		}
		if d, err := time.Parse("2006-01-02", t); err == nil {
			return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

func readTime(ext map[string]any, key, code string, problem func(string)) *time.Time {
	raw, ok := ext[key]
	if !ok || raw == nil || raw == "" {
		return nil
	}
	ts, ok := ParseTime(raw)
	if !ok {
		problem(code)
		return nil
	}
	return &ts
}

func readClaims(raw any, problem func(string)) []DeclaredClaim {
	list, ok := raw.([]any)
	if !ok {
		if raw != nil {
			problem("invalid-claims")
		}
		return nil
	}
	if len(list) > MaxDeclaredClaims {
		problem("too-many-claims")
		list = list[:MaxDeclaredClaims]
	}
	var out []DeclaredClaim
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			problem("invalid-claims")
			continue
		}
		c := DeclaredClaim{Subject: scalar(entry["subject"]), Predicate: scalar(entry["predicate"]), Value: scalar(entry["value"]),
			Scope: scalar(entry["scope"]), Quote: scalar(entry["quote"])}
		if c.Predicate == "" || c.Value == "" || c.Quote == "" || !PredicateRE.MatchString(c.Predicate) || len(c.Value) > MaxValueBytes || len(c.Quote) > MaxQuoteBytes {
			problem("invalid-claim")
			continue
		}
		c.ValidFrom = readTime(entry, "valid_from", "invalid-claim", problem)
		c.ValidUntil = readTime(entry, "valid_until", "invalid-claim", problem)
		if c.ValidFrom != nil && c.ValidUntil != nil && !c.ValidUntil.After(*c.ValidFrom) {
			problem("invalid-claim")
			continue
		}
		out = append(out, c)
	}
	return out
}

// Bounds on declared claims.
const (
	MaxDeclaredClaims = 20
	MaxValueBytes     = 200
	MaxQuoteBytes     = 400
)

// PredicateRE is the shape of a claim predicate.
var PredicateRE = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

func scalar(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	case time.Time:
		return t.UTC().Format(time.RFC3339)
	default:
		return strings.TrimSpace(fmt.Sprint(t))
	}
}

func asStrings(v any) []string {
	var out []string
	switch t := v.(type) {
	case nil:
	case string:
		if s := strings.TrimSpace(t); s != "" {
			out = append(out, s)
		}
	case []any:
		for _, item := range t {
			if s := scalar(item); s != "" {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}
