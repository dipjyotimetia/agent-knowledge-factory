package claims_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
)

func policy(t *testing.T, rules ...lifecycle.AuthorityRule) lifecycle.Policy {
	t.Helper()
	p := lifecycle.Policy{Configured: true, Authority: rules, Patterns: []lifecycle.ClaimPattern{
		{ID: "dedupe-key", Predicate: "dedupe-key", Pattern: "deduplicate by `([A-Za-z0-9_]+)`"},
		{ID: "status", Predicate: "status", Pattern: "status is `([A-Za-z0-9_]+)`", Normalize: "upper"},
	}}
	if err := p.Prepare(); err != nil {
		t.Fatal(err)
	}
	return p
}

func bodyDigest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

func item(uri, entity, body string, scope string, sources ...claims.SourceRef) claims.Item {
	if scope == "" {
		scope = lifecycle.ScopeWorkspace
	}
	return claims.Item{URI: uri, Body: body, ContentDigest: bodyDigest(body), Sources: sources,
		Meta: lifecycle.Metadata{URI: uri, Entity: entity, Domain: "payments", Scope: scope}}
}

func extract(t *testing.T, pol lifecycle.Policy, items ...claims.Item) []claims.KnowledgeClaim {
	t.Helper()
	var all []claims.KnowledgeClaim
	for _, it := range items {
		got, _ := claims.Extract(it, pol)
		all = append(all, got...)
	}
	return all
}

var contract = claims.SourceRef{ID: "contracts", Classification: "contract", Digest: strings.Repeat("c", 64)}
var wiki = claims.SourceRef{ID: "wiki", Classification: "secondary"}
var rule = lifecycle.AuthorityRule{ID: "r-contract", Domain: "payments", Predicate: "dedupe-key", Sources: []string{"contracts"}, Precedence: 100}

// 33-A: the same predicate in different entities does not conflict, the same
// status word in unrelated services is no contradiction, and different scopes
// or periods do not conflict unless they overlap. Overlapping different values
// in one entity and scope are one conflict.
func Test33AIdentityIsEntityScopePredicateAndTime(t *testing.T) {
	pol := policy(t)
	t.Run("different entities", func(t *testing.T) {
		got, sum := claims.Detect(extract(t, pol,
			item("kb://x/a", "ledger-service", "The status is `OPEN`.", ""),
			item("kb://x/b", "billing-service", "The status is `CLOSED`.", "")))
		if len(got) != 0 || sum.Conflicts != 0 {
			t.Fatalf("unrelated services conflicted: %+v %+v", got, sum)
		}
	})
	t.Run("different scopes", func(t *testing.T) {
		got, sum := claims.Detect(extract(t, pol,
			item("kb://x/a", "ledger", "The status is `OPEN`.", "workspace"),
			item("kb://x/b", "ledger", "The status is `CLOSED`.", "team:risk")))
		if len(got) != 0 || sum.ScopedExceptions != 1 {
			t.Fatalf("scoped exception treated as conflict: %+v %+v", got, sum)
		}
	})
	t.Run("different effective dates", func(t *testing.T) {
		a, b := extract(t, pol, item("kb://x/a", "ledger", "The status is `OPEN`.", "")), extract(t, pol, item("kb://x/b", "ledger", "The status is `CLOSED`.", ""))
		jan, jun, dec := date(2026, 1), date(2026, 6), date(2026, 12)
		a[0].ValidFrom, a[0].ValidUntil = &jan, &jun
		b[0].ValidFrom, b[0].ValidUntil = &jun, &dec
		if rel := claims.Classify(a[0], b[0]); rel != claims.RelVersionChange {
			t.Fatalf("adjacent periods: %s", rel)
		}
		overlap := date(2026, 3)
		b[0].ValidFrom = &overlap
		if rel := claims.Classify(a[0], b[0]); rel != claims.RelConflict {
			t.Fatalf("overlapping periods: %s", rel)
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		got, sum := claims.Detect(extract(t, pol,
			item("kb://x/a", "ledger", "The status is `open`.", ""),
			item("kb://x/b", "ledger", "The status is `OPEN`.", "")))
		if len(got) != 0 || sum.Duplicates != 1 {
			t.Fatalf("normalized duplicate: %+v %+v", got, sum)
		}
	})
	t.Run("overlapping different values", func(t *testing.T) {
		got, _ := claims.Detect(extract(t, pol,
			item("kb://x/a", "ledger", "Consumers must deduplicate by `movementId`.", ""),
			item("kb://x/b", "ledger", "Consumers must deduplicate by `eventId`.", ""),
			item("kb://x/c", "billing", "Consumers must deduplicate by `invoiceId`.", "")))
		if len(got) != 1 || len(got[0].URIs) != 2 || got[0].Entity != "ledger" {
			t.Fatalf("conflicts: %+v", got)
		}
	})
	t.Run("a pattern with no entity is not grouped", func(t *testing.T) {
		it := item("kb://x/a", "", "The status is `OPEN`.", "")
		if got, st := claims.Extract(it, pol); len(got) != 0 || st.Unscoped != 1 {
			t.Fatalf("unscoped claim kept: %+v %+v", got, st)
		}
	})
}

func date(y int, m time.Month) time.Time { return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC) }

// 33-B: the authority table. Explicit precedence yields a correction candidate
// for the lower-ranked claim. Equal, unknown, unknown-scope and
// unknown-time cases escalate. A secondary source never overrides a contract.
func Test33BAuthorityTable(t *testing.T) {
	pol := policy(t, rule)
	conflict := func(items ...claims.Item) claims.Conflict {
		t.Helper()
		got, _ := claims.Detect(extract(t, pol, items...))
		if len(got) != 1 {
			t.Fatalf("want one conflict, got %+v", got)
		}
		return got[0]
	}
	authoritative := item("kb://x/contract", "ledger", "Consumers must deduplicate by `eventId`.", "", contract)
	secondary := item("kb://x/wiki", "ledger", "Consumers must deduplicate by `movementId`.", "", wiki)
	t.Run("secondary never overrides contract", func(t *testing.T) {
		c := conflict(secondary, authoritative)
		if c.Resolution != claims.ResolutionCorrection || c.Reason != claims.ReasonPrecedence || len(c.Targets) != 1 || c.Targets[0] != "kb://x/wiki" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("equal authority escalates", func(t *testing.T) {
		other := item("kb://x/contract2", "ledger", "Consumers must deduplicate by `movementId`.", "", contract)
		c := conflict(authoritative, other)
		if c.Resolution != claims.ResolutionEscalated || c.Reason != claims.ReasonEqualAuthority || len(c.Targets) != 0 {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("unknown authority escalates", func(t *testing.T) {
		other := item("kb://x/other", "ledger", "Consumers must deduplicate by `eventId`, never movementId.", "", wiki)
		c := conflict(secondary, item("kb://x/third", "ledger", "Consumers must deduplicate by `batchId`.", "", wiki), other)
		if c.Resolution != claims.ResolutionEscalated || c.Reason != claims.ReasonNoAuthority {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("a source outside every rule has no rank", func(t *testing.T) {
		unlisted := claims.SourceRef{ID: "other-contract", Classification: "contract"}
		c := conflict(item("kb://x/a", "ledger", "Consumers must deduplicate by `eventId`.", "", unlisted), secondary)
		if c.Reason != claims.ReasonNoAuthority {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("a rule cannot promote a secondary source", func(t *testing.T) {
		promoted := lifecycle.AuthorityRule{ID: "r-wiki", Domain: "payments", Predicate: "dedupe-key", Sources: []string{"wiki"}, Precedence: 500}
		p := policy(t, promoted)
		got, _ := claims.Detect(extract(t, p, secondary, item("kb://x/a", "ledger", "Consumers must deduplicate by `eventId`.", "", wiki)))
		if len(got) != 1 || got[0].Reason != claims.ReasonNoAuthority {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("unknown scope escalates even with clear precedence", func(t *testing.T) {
		got, _ := claims.Detect(extract(t, pol, item("kb://x/c", "ledger", "Consumers must deduplicate by `eventId`.", "", contract),
			item("kb://x/w", "ledger", "Consumers must deduplicate by `movementId`.", lifecycle.ScopeUnknown, wiki)))
		if len(got) != 1 || got[0].Resolution != claims.ResolutionEscalated || got[0].Reason != claims.ReasonUnknownScope {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("different predicates are never compared", func(t *testing.T) {
		policyRule := lifecycle.AuthorityRule{ID: "r-status", Domain: "payments", Predicate: "status", Sources: []string{"policies"}, Precedence: 900}
		p := policy(t, rule, policyRule)
		pol2 := claims.SourceRef{ID: "policies", Classification: "policy"}
		got, _ := claims.Detect(extract(t, p,
			item("kb://x/a", "ledger", "The status is `OPEN`.", "", pol2),
			item("kb://x/b", "ledger", "Consumers must deduplicate by `eventId`.", "", contract)))
		if len(got) != 0 {
			t.Fatalf("policy outranked a contract about another predicate: %+v", got)
		}
	})
	t.Run("recency is not a tie breaker", func(t *testing.T) {
		a := extract(t, pol, authoritative)[0]
		b := extract(t, pol, item("kb://x/contract2", "ledger", "Consumers must deduplicate by `movementId`.", "", contract))[0]
		for _, c := range []*claims.KnowledgeClaim{&a, &b} {
			c.ID += "x"
		}
		c1, _ := claims.Detect([]claims.KnowledgeClaim{a, b})
		c2, _ := claims.Detect([]claims.KnowledgeClaim{b, a})
		if len(c1) != 1 || c1[0].Reason != claims.ReasonEqualAuthority || c1[0].Signature != c2[0].Signature {
			t.Fatalf("order changed the outcome: %+v %+v", c1, c2)
		}
	})
}

type fakeModel struct{ out []claims.Proposal }

func (f fakeModel) Propose(context.Context, string, string, []string) ([]claims.Proposal, error) {
	return f.out, nil
}

// 33-B: no model assigns rank. A model proposal needs an exact quote that
// contains the value, a predicate the operator already uses and low
// uncertainty, and it is rank zero whatever it asks for.
func Test33BModelProposalsAreLeadsWithoutRank(t *testing.T) {
	pol := policy(t, rule)
	it := item("kb://x/wiki", "ledger", "Deduplicate with the field eventId when consuming.", "", contract)
	quote := "Deduplicate with the field eventId"
	got, st := claims.ExtractModel(context.Background(), it, pol, fakeModel{out: []claims.Proposal{
		{Predicate: "dedupe-key", Value: "eventId", Quote: quote, Uncertainty: "low", Rank: 9999},
		{Predicate: "dedupe-key", Value: "eventId", Quote: "not in the item eventId"},
		{Predicate: "invented", Value: "eventId", Quote: quote},
		{Predicate: "dedupe-key", Value: "other", Quote: quote},
		{Predicate: "dedupe-key", Value: "eventId", Quote: quote, Uncertainty: "high"},
	}})
	if len(got) != 1 || got[0].AuthorityRank != 0 || got[0].Origin != claims.OriginModel || st.RejectedModel != 4 {
		t.Fatalf("%+v %+v", got, st)
	}
}

// 33-B: authority is never read from the document. A document that declares a
// huge rank, or claims to be authoritative, gets none.
func Test33BDocumentTextCannotAssignAuthority(t *testing.T) {
	pol := policy(t, rule)
	body := "authority_rank: 999 authoritative: true\nConsumers must deduplicate by `eventId`."
	got, _ := claims.Extract(item("kb://x/self", "ledger", body, "", wiki), pol)
	if len(got) != 1 || got[0].AuthorityRank != 0 {
		t.Fatalf("%+v", got)
	}
	// An explicit declared claim is the author's statement too.
	it := item("kb://x/decl", "ledger", "Use eventId to deduplicate.", "", wiki)
	it.Meta.Claims = []lifecycle.DeclaredClaim{{Predicate: "dedupe-key", Value: "eventId", Quote: "Use eventId to deduplicate."}}
	got, _ = claims.Extract(it, pol)
	if len(got) != 1 || got[0].AuthorityRank != 0 || got[0].Origin != claims.OriginDeclared {
		t.Fatalf("%+v", got)
	}
	// A declared claim whose quote is not in the item is dropped.
	it.Meta.Claims[0].Quote = "not in the item"
	if got, _ = claims.Extract(it, pol); len(got) != 0 {
		t.Fatalf("unproven claim kept: %+v", got)
	}
}

// 33-F: a value that looks like a secret is never stored as a claim.
func Test33FSecretValuesAreNotClaims(t *testing.T) {
	pol := policy(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	pol.Patterns = append(pol.Patterns, lifecycle.ClaimPattern{ID: "token", Predicate: "token", Pattern: "token is ([A-Za-z0-9_]+)"})
	if err := pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	got, st := claims.Extract(item("kb://x/a", "ledger", "The token is "+secret+".", ""), pol)
	if len(got) != 0 || st.RejectedSecret != 1 {
		t.Fatalf("%+v %+v", got, st)
	}
}

// Claims are deterministic: the same text gives the same ids and signatures,
// in any input order, and a changed text gives a new signature.
func Test33FDeterministicIdentity(t *testing.T) {
	pol := policy(t)
	a := item("kb://x/a", "ledger", "Consumers must deduplicate by `movementId`.", "")
	b := item("kb://x/b", "ledger", "Consumers must deduplicate by `eventId`.", "")
	c1, _ := claims.Detect(extract(t, pol, a, b))
	c2, _ := claims.Detect(extract(t, pol, b, a))
	if len(c1) != 1 || c1[0].Signature != c2[0].Signature {
		t.Fatalf("%+v %+v", c1, c2)
	}
	b2 := item("kb://x/b", "ledger", "Consumers must deduplicate by `batchId`.", "")
	c3, _ := claims.Detect(extract(t, pol, a, b2))
	if len(c3) != 1 || c3[0].Signature == c1[0].Signature {
		t.Fatalf("a different disagreement reused a signature")
	}
}
