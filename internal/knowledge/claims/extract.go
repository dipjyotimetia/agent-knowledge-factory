package claims

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/google/uuid"
)

// Origins of a claim.
const (
	OriginContract = "contract"
	OriginPattern  = "pattern"
	OriginDeclared = "declared"
	OriginModel    = "model"
)

// Classifications that carry authority. The registry assigns them to sources.
const (
	ClassContract = "contract"
	ClassPolicy   = "policy"
)

// MaxValueBytes bounds a normalized value.
const MaxValueBytes = 200

// KnowledgeClaim is the typed claim of one item of one release.
type KnowledgeClaim struct {
	ID             string
	URI            string
	Domain         string
	Entity         string
	Predicate      string
	Value          string
	Scope          string
	ValidFrom      *time.Time
	ValidUntil     *time.Time
	SpanIDs        []string
	Origin         string
	AuthorityRank  int
	Rule           string
	Source         string
	SnapshotDigest string
	ContentDigest  string
	ScopeUnknown   bool
	TimeUnknown    bool
}

// GroupKey is what two claims must share to be compared at all.
func (c KnowledgeClaim) GroupKey() string {
	return digest("group", c.Domain, c.Entity, c.Predicate)
}

// IdentityKey adds the scope. It is the stored claim identity.
func (c KnowledgeClaim) IdentityKey() string {
	return digest("identity", c.Domain, c.Entity, c.Scope, c.Predicate)
}

// SourceRef is one registered source an item cites, as the registry knows it.
// The classification is server-assigned.
type SourceRef struct {
	ID             string
	Classification string
	Digest         string
}

// Item is the input of extraction.
type Item struct {
	URI      string
	Path     string
	ItemType string
	Body     string
	Meta     lifecycle.Metadata
	Contract *dataaccess.Contract
	Sources  []SourceRef
	// ContentDigest is the digest of the item text.
	ContentDigest string
}

// Stats counts what extraction skipped. Counts only, never values.
type Stats struct {
	Unscoped       int
	RejectedSecret int
	RejectedModel  int
}

// Proposal is a claim tuple a model proposes for an item.
type Proposal struct {
	Predicate   string
	Value       string
	Quote       string
	Uncertainty string
	// Rank is ignored. A model cannot assign authority.
	Rank int
}

// Proposer is an optional, bounded model that proposes claim tuples. Its output
// is a lead and passes the same validators as any other claim.
type Proposer interface {
	Propose(ctx context.Context, uri, body string, predicates []string) ([]Proposal, error)
}

// MaxModelClaims bounds the tuples accepted from the model for one item.
const MaxModelClaims = 10

func digest(parts ...string) string {
	sum := sha256.Sum256([]byte("akf-claims/v1\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

var claimNS = uuid.MustParse("6c3b6c58-1d7e-5c1f-8f1b-0a5e5d9b2f44")

// Extract returns the deterministic claims of one item, in a stable order.
func Extract(it Item, pol lifecycle.Policy) ([]KnowledgeClaim, Stats) {
	var st Stats
	var out []KnowledgeClaim
	seen := map[string]bool{}
	timeUnknown := false
	for _, p := range it.Meta.Problems {
		if strings.Contains(p, "valid") || p == "invalid-interval" {
			timeUnknown = true
		}
	}
	base := func(predicate, entity, value, scope string, origin string, spans []string) (KnowledgeClaim, bool) {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > MaxValueBytes || entity == "" || predicate == "" {
			return KnowledgeClaim{}, false
		}
		if policy.Redact(value) != value {
			st.RejectedSecret++
			return KnowledgeClaim{}, false
		}
		c := KnowledgeClaim{URI: it.URI, Domain: it.Meta.Domain, Entity: entity, Predicate: predicate, Value: value, Scope: scope,
			ValidFrom: it.Meta.ValidFrom, ValidUntil: it.Meta.ValidUntil, SpanIDs: spans, Origin: origin, ContentDigest: it.ContentDigest,
			ScopeUnknown: scope == lifecycle.ScopeUnknown || scope == "", TimeUnknown: timeUnknown}
		if c.ScopeUnknown {
			c.Scope = lifecycle.ScopeUnknown
		}
		rank(&c, it, pol)
		key := c.IdentityKey() + "\n" + c.Value + "\n" + c.Origin
		if seen[key] {
			return KnowledgeClaim{}, false
		}
		seen[key] = true
		c.ID = uuid.NewSHA1(claimNS, []byte(it.URI+"\n"+key+"\n"+it.ContentDigest)).String()
		return c, true
	}
	add := func(c KnowledgeClaim, ok bool) {
		if ok {
			out = append(out, c)
		}
	}
	scope := it.Meta.Scope
	if it.Contract != nil {
		for _, f := range contractFacts(*it.Contract) {
			add(base(f[0], it.Contract.ID, f[1], scope, OriginContract, nil))
		}
		out = setDomain(out, it.Contract.Domain)
	}
	walk := func(patterns []lifecycle.ClaimPattern) {
		for _, p := range patterns {
			if p.Domain != "" && p.Domain != it.Meta.Domain {
				continue
			}
			re := p.Regexp()
			if re == nil {
				continue
			}
			entity := it.Meta.Entity
			if entity == "" {
				entity = p.Subject
			}
			for _, m := range re.FindAllStringSubmatchIndex(it.Body, 64) {
				if len(m) < 4 || m[2] < 0 {
					continue
				}
				if entity == "" {
					st.Unscoped++
					continue
				}
				value := strings.Trim(normalize(it.Body[m[2]:m[3]], p.Normalize), " .,;")
				// "must not" is the never-rule, not a must-rule.
				if p.Predicate == "must" && strings.HasPrefix(value, "not ") {
					continue
				}
				add(base(p.Predicate, entity, value, scope, OriginPattern, []string{span(it.ContentDigest, m[2], m[3])}))
			}
		}
	}
	walk(pol.Patterns)
	if pol.Structured {
		walk(builtinPatterns())
	}
	for _, d := range it.Meta.Claims {
		start := strings.Index(it.Body, d.Quote)
		if start < 0 || !strings.Contains(d.Quote, d.Value) {
			continue
		}
		entity := d.Subject
		if entity == "" {
			entity = it.Meta.Entity
		}
		if entity == "" {
			st.Unscoped++
			continue
		}
		sc := d.Scope
		if sc == "" {
			sc = scope
		}
		c, ok := base(d.Predicate, entity, d.Value, sc, OriginDeclared, []string{span(it.ContentDigest, start, start+len(d.Quote))})
		if ok {
			if d.ValidFrom != nil {
				c.ValidFrom = d.ValidFrom
			}
			if d.ValidUntil != nil {
				c.ValidUntil = d.ValidUntil
			}
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, st
}

// ExtractModel validates the tuples a model proposed. A tuple needs a
// predicate the operator already uses, a quote that is in the item, a value
// inside that quote, no secret, and not high uncertainty. The result is rank
// zero by construction.
func ExtractModel(ctx context.Context, it Item, pol lifecycle.Policy, prop Proposer) ([]KnowledgeClaim, Stats) {
	var st Stats
	if prop == nil || it.Meta.Entity == "" {
		return nil, st
	}
	allowed := map[string]bool{}
	var names []string
	for _, p := range pol.Patterns {
		if !allowed[p.Predicate] {
			allowed[p.Predicate] = true
			names = append(names, p.Predicate)
		}
	}
	for _, r := range pol.Authority {
		if r.Predicate != "*" && !allowed[r.Predicate] {
			allowed[r.Predicate] = true
			names = append(names, r.Predicate)
		}
	}
	if pol.Structured {
		for _, p := range builtinPatterns() {
			if !allowed[p.Predicate] {
				allowed[p.Predicate] = true
				names = append(names, p.Predicate)
			}
		}
	}
	sort.Strings(names)
	proposals, err := prop.Propose(ctx, it.URI, it.Body, names)
	if err != nil {
		return nil, st
	}
	var out []KnowledgeClaim
	for i, p := range proposals {
		if i >= MaxModelClaims {
			st.RejectedModel++
			continue
		}
		start := strings.Index(it.Body, p.Quote)
		if !allowed[p.Predicate] || p.Quote == "" || start < 0 || p.Value == "" || !strings.Contains(p.Quote, p.Value) ||
			len(p.Value) > MaxValueBytes || p.Uncertainty == "high" || policy.Redact(p.Value) != p.Value {
			st.RejectedModel++
			continue
		}
		c := KnowledgeClaim{URI: it.URI, Domain: it.Meta.Domain, Entity: it.Meta.Entity, Predicate: p.Predicate, Value: strings.TrimSpace(p.Value),
			Scope: it.Meta.Scope, ValidFrom: it.Meta.ValidFrom, ValidUntil: it.Meta.ValidUntil, Origin: OriginModel, ContentDigest: it.ContentDigest,
			SpanIDs: []string{span(it.ContentDigest, start, start+len(p.Quote))}, ScopeUnknown: it.Meta.Scope == lifecycle.ScopeUnknown}
		c.ID = uuid.NewSHA1(claimNS, []byte(it.URI+"\n"+c.IdentityKey()+"\n"+c.Value+"\n"+c.Origin+"\n"+it.ContentDigest)).String()
		out = append(out, c)
	}
	return out, st
}

func setDomain(claims []KnowledgeClaim, domain string) []KnowledgeClaim {
	if domain == "" {
		return claims
	}
	for i := range claims {
		if claims[i].Origin == OriginContract && claims[i].Domain == "" {
			claims[i].Domain = domain
		}
	}
	return claims
}

// rank assigns authority from the policy and the item's registered sources.
// Only a source the registry classifies as contract or policy counts.
func rank(c *KnowledgeClaim, it Item, pol lifecycle.Policy) {
	var ids []string
	for _, s := range it.Sources {
		if s.Classification == ClassContract || s.Classification == ClassPolicy {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if rule, ok := pol.Rule(c.Domain, c.Predicate, ids); ok {
		c.AuthorityRank, c.Rule = rule.Precedence, rule.ID
		for _, id := range ids {
			for _, rs := range rule.Sources {
				if id == rs && c.Source == "" {
					c.Source = id
				}
			}
		}
		for _, s := range it.Sources {
			if s.ID == c.Source {
				c.SnapshotDigest = s.Digest
			}
		}
	}
}

func contractFacts(c dataaccess.Contract) [][2]string {
	perms := append([]string(nil), c.Access.RequiredPermissions...)
	sort.Strings(perms)
	facts := [][2]string{
		{"access.tool", c.Access.Tool}, {"access.mode", c.Access.Mode}, {"access.operation", c.Access.Operation},
		{"provider", c.Provider}, {"required-permissions", strings.Join(perms, ",")},
		{"source-ref", c.SourceRef.ConnectionID + "/" + c.SourceRef.ResourceID},
	}
	var out [][2]string
	for _, f := range facts {
		if f[1] != "" && f[1] != "/" {
			out = append(out, f)
		}
	}
	return out
}

func normalize(v, mode string) string {
	v = strings.TrimSpace(v)
	switch mode {
	case "lower":
		return strings.ToLower(v)
	case "upper":
		return strings.ToUpper(v)
	}
	return v
}

func span(digest string, start, end int) string {
	d := digest
	if len(d) > 12 {
		d = d[:12]
	}
	return fmt.Sprintf("%s:%d-%d", d, start, end)
}

// BodyDigest is the content digest of an item body for local scans.
func BodyDigest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}
