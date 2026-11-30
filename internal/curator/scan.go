package curator

import (
	"sort"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
)

// Document is one raw document of a local scan. Entity and Domain are what the
// author or the operator attributes to it. Nothing here is authority.
type Document struct {
	Path   string
	Body   string
	Entity string
	Domain string
	Scope  string
}

// ScanClaims compares the claims of raw documents with the configured claim
// patterns. It is the entity-aware successor of the token-only scan (KF-21):
// two documents conflict only when they make claims about the same entity and
// predicate whose scopes and validity overlap and whose values differ. The same
// status word in two unrelated services is not a conflict. Authority comes from
// the policy and is zero here, because a raw document has no registered source,
// so every conflict is escalated. The persisted scan of the active release
// (internal/governance) assigns authority from the registry.
func ScanClaims(docs []Document, pol lifecycle.Policy) ([]claims.Conflict, claims.Summary) {
	sorted := append([]Document(nil), docs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var all []claims.KnowledgeClaim
	for _, d := range sorted {
		scope := d.Scope
		if scope == "" {
			scope = lifecycle.ScopeWorkspace
		}
		item := claims.Item{URI: "doc://" + d.Path, Path: d.Path, Body: d.Body, ContentDigest: claims.BodyDigest(d.Body),
			Meta: lifecycle.Metadata{URI: "doc://" + d.Path, Entity: d.Entity, Domain: d.Domain, Scope: scope}}
		got, _ := claims.Extract(item, pol)
		all = append(all, got...)
	}
	return claims.Detect(all)
}
