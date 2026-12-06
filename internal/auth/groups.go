package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/golang-jwt/jwt/v5"
)

// Bounds on what a token's group claims may contribute.
const (
	maxGroupValues    = 256
	maxGroupValueSize = 256
	maxPrincipalTags  = 256
)

// claimGroups reads the configured group claims. A claim may be a string or an
// array of strings. Other types, oversized values and values past the bound
// are ignored: they can only fail to match a mapping, never grant.
func claimGroups(claims jwt.MapClaims, names []string) []string {
	var out []string
	add := func(s string) {
		if s != "" && len(s) <= maxGroupValueSize && len(out) < maxGroupValues {
			out = append(out, s)
		}
	}
	for _, name := range names {
		switch v := claims[name].(type) {
		case string:
			add(v)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					add(s)
				}
			}
		}
	}
	return out
}

// groupPrincipal admits a subject that is not in the allowlist when its groups
// map to exactly one configured role. Groups that map to two roles reject the
// token rather than pick one.
func (v *OAuthVerifier) groupPrincipal(subject string, groups []string) (config.MCPPrincipal, error) {
	if len(v.cfg.GroupRoles) == 0 || v.cfg.GroupWorkspace == "" {
		return config.MCPPrincipal{}, invalid("unmapped")
	}
	role := ""
	for _, g := range groups {
		r, ok := v.cfg.GroupRoles[g]
		if !ok {
			continue
		}
		if role != "" && role != r {
			return config.MCPPrincipal{}, invalid("ambiguous_group_role")
		}
		role = r
	}
	if role == "" {
		return config.MCPPrincipal{}, invalid("unmapped")
	}
	actor := groupActorID(subject)
	if !domain.ValidClientActorID(actor) {
		return config.MCPPrincipal{}, invalid("subject")
	}
	return config.MCPPrincipal{Subject: subject, WorkspaceID: v.cfg.GroupWorkspace, ActorID: actor, Role: role}, nil
}

// groupActorID derives a stable actor id from the subject. A subject that is
// already a valid actor id keeps its readable form; any other is hashed.
func groupActorID(subject string) string {
	candidate := config.OIDCGroupActorPrefix + subject
	if domain.ValidClientActorID(candidate) {
		return candidate
	}
	sum := sha256.Sum256([]byte(subject))
	return config.OIDCGroupActorPrefix + hex.EncodeToString(sum[:16])
}

// mergeTags unions the principal's configured tags with the tags of every
// mapped group. Tags are lowercased, deduped and sorted. A union past the
// bound rejects the token.
func (v *OAuthVerifier) mergeTags(base []string, groups []string) ([]string, bool) {
	contributes := false
	for _, g := range groups {
		contributes = contributes || len(v.cfg.GroupTags[g]) > 0
	}
	if !contributes {
		// No mapped group: the configured tags stand exactly as before.
		return append([]string(nil), base...), true
	}
	var out []string
	seen := map[string]bool{}
	add := func(tag string) {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag != "" && !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	for _, t := range base {
		add(t)
	}
	for _, g := range groups {
		for _, t := range v.cfg.GroupTags[g] {
			add(t)
		}
	}
	if len(out) > maxPrincipalTags {
		return nil, false
	}
	if len(out) == 0 {
		return nil, true
	}
	slices.Sort(out)
	return out, true
}
