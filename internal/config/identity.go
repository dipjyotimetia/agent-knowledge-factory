package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Identity configures who may call the HTTP control API (/v1) and how often.
// Static bearer tokens stay under Tokens. OIDC adds verified JWT access tokens
// from an external identity provider; both can be on at once.
type Identity struct {
	OIDC      OIDC      `yaml:"oidc"`
	RateLimit RateLimit `yaml:"rate_limit"`
}

// OIDC is the resource-server profile for /v1. It reuses the remote MCP
// verifier: exact issuer, exact audience, required expiry, asymmetric
// algorithms only, keys from one JWKS URL. A verified subject is admitted only
// through Principals or through an explicit GroupRoles entry.
type OIDC struct {
	Enabled    bool     `yaml:"enabled"`
	Issuer     string   `yaml:"issuer"`
	Audience   string   `yaml:"audience"`
	JWKSURL    string   `yaml:"jwks_url"`
	Algorithms []string `yaml:"algorithms"`
	ClockSkew  string   `yaml:"clock_skew"`
	// GroupClaims names the token claims that carry IdP groups or roles.
	// Defaults to ["groups"]. A claim value is never used as a role or a tag
	// directly: it only selects a GroupRoles or GroupTags entry.
	GroupClaims []string        `yaml:"group_claims"`
	Principals  []OIDCPrincipal `yaml:"principals"`
	// GroupRoles admits a subject that is not in Principals when one of its
	// groups maps to a role. The subject is bound to the process workspace and
	// to the actor id OIDCGroupActorPrefix + subject. Two groups that map to
	// different roles reject the token.
	GroupRoles []GroupRole `yaml:"group_roles"`
	// GroupTags adds authz tags to a verified principal for each mapped group.
	GroupTags []GroupTags `yaml:"group_tags"`
}

// OIDCPrincipal binds a verified subject (and optional client) to the same
// actor contract as a static token.
type OIDCPrincipal struct {
	Subject     string   `yaml:"subject"`
	ClientID    string   `yaml:"client_id"`
	WorkspaceID string   `yaml:"workspace_id"`
	ActorID     string   `yaml:"actor_id"`
	Role        string   `yaml:"role"`
	AuthzTags   []string `yaml:"authz_tags,omitempty"`
}

// GroupRole maps one IdP group value to a control API role.
type GroupRole struct {
	Group string `yaml:"group"`
	Role  string `yaml:"role"`
}

// GroupTags maps one IdP group value to authz tags. Unknown groups grant no tag.
type GroupTags struct {
	Group string   `yaml:"group"`
	Tags  []string `yaml:"tags"`
}

// RateLimit bounds /v1 calls per authenticated actor. It is on by default.
type RateLimit struct {
	// Enabled defaults to true. Set false to turn the limit off.
	Enabled           *bool `yaml:"enabled"`
	RequestsPerMinute int   `yaml:"requests_per_minute"`
	MaxConcurrent     int   `yaml:"max_concurrent"`
}

// Identity defaults and ceilings.
const (
	// OIDCGroupActorPrefix starts the actor id of a subject admitted by a
	// group role. Configured actor ids may not use it while group roles are on.
	OIDCGroupActorPrefix          = "oidc-"
	DefaultAPIRequestsPerMinute   = 600
	MaxAPIRequestsPerMinute       = 60000
	DefaultAPIConcurrentRequests  = 32
	MaxAPIConcurrentRequests      = 1000
	maxGroupMappings              = 1000
	defaultOIDCGroupClaim         = "groups"
	identityMaxStringField        = 256
	identityMaxGroupClaimNameSize = 128
)

var claimNamePattern = regexp.MustCompile(`^[A-Za-z0-9_:/.-]{1,128}$`)

// On reports whether the /v1 rate limit applies.
func (r RateLimit) On() bool { return r.Enabled == nil || *r.Enabled }

// PerMinute is the per-actor request quota.
func (r RateLimit) PerMinute() int {
	return clampDefault(r.RequestsPerMinute, DefaultAPIRequestsPerMinute, MaxAPIRequestsPerMinute)
}

// Concurrent is the per-actor in-flight request bound.
func (r RateLimit) Concurrent() int {
	return clampDefault(r.MaxConcurrent, DefaultAPIConcurrentRequests, MaxAPIConcurrentRequests)
}

// Claims returns the group claim names, defaulting to "groups".
func (o OIDC) Claims() []string {
	if len(o.GroupClaims) == 0 {
		return []string{defaultOIDCGroupClaim}
	}
	return o.GroupClaims
}

// OAuthAlgorithms returns the accepted signing algorithms.
func (o OIDC) OAuthAlgorithms() []string {
	return MCPAuth{Algorithms: o.Algorithms}.OAuthAlgorithms()
}

// Skew is the tolerated clock difference for token expiry.
func (o OIDC) Skew() time.Duration { return MCPAuth{ClockSkew: o.ClockSkew}.Skew() }

// AllowlistPrincipals returns Principals in the shape the shared verifier reads.
func (o OIDC) AllowlistPrincipals() []MCPPrincipal {
	out := make([]MCPPrincipal, 0, len(o.Principals))
	for _, p := range o.Principals {
		out = append(out, MCPPrincipal{
			Subject: p.Subject, ClientID: p.ClientID, WorkspaceID: p.WorkspaceID,
			ActorID: p.ActorID, Role: p.Role, AuthzTags: append([]string(nil), p.AuthzTags...),
		})
	}
	return out
}

// RoleMap returns GroupRoles as group -> role.
func (o OIDC) RoleMap() map[string]string {
	out := make(map[string]string, len(o.GroupRoles))
	for _, g := range o.GroupRoles {
		out[g.Group] = g.Role
	}
	return out
}

// TagMap returns group -> tags for a list of GroupTags entries.
func TagMap(in []GroupTags) map[string][]string {
	out := make(map[string][]string, len(in))
	for _, g := range in {
		out[g.Group] = append(out[g.Group], g.Tags...)
	}
	return out
}

// Validate fails closed. Nothing about OIDC is checked while it is disabled.
func (i Identity) Validate(dev bool, workspaceID string) error {
	r := i.RateLimit
	if r.RequestsPerMinute < 0 || r.MaxConcurrent < 0 ||
		r.RequestsPerMinute > MaxAPIRequestsPerMinute || r.MaxConcurrent > MaxAPIConcurrentRequests {
		return fmt.Errorf("identity.rate_limit: requests_per_minute must be 0 to %d and max_concurrent 0 to %d", MaxAPIRequestsPerMinute, MaxAPIConcurrentRequests)
	}
	if !i.OIDC.Enabled {
		return nil
	}
	return i.OIDC.validate(dev, workspaceID)
}

func (o OIDC) validate(dev bool, workspaceID string) error {
	if err := validAuthURL("identity.oidc.issuer", o.Issuer, dev); err != nil {
		return err
	}
	if err := validAuthURL("identity.oidc.jwks_url", o.JWKSURL, dev); err != nil {
		return err
	}
	if o.Audience == "" || len(o.Audience) > identityMaxStringField {
		return errors.New("identity.oidc.audience is required: the exact aud value issued for this control API")
	}
	for _, alg := range o.Algorithms {
		if !oauthAlgorithms[alg] {
			return fmt.Errorf("identity.oidc.algorithms: %q is not accepted (use RS256, ES256 or EdDSA)", alg)
		}
	}
	if o.ClockSkew != "" {
		if d, err := time.ParseDuration(o.ClockSkew); err != nil || d < 0 || d > MCPMaxClockSkew {
			return errors.New("identity.oidc.clock_skew must be between 0 and 5m")
		}
	}
	if err := validateGroupClaims("identity.oidc.group_claims", o.GroupClaims); err != nil {
		return err
	}
	if len(o.Principals) == 0 && len(o.GroupRoles) == 0 {
		return errors.New("identity.oidc needs principals or group_roles: a verified subject is admitted only through an explicit mapping")
	}
	if len(o.Principals) > MCPMaxPrincipals {
		return errors.New("identity.oidc.principals has too many entries")
	}
	seen := map[[2]string]bool{}
	for _, p := range o.Principals {
		if err := p.validate(workspaceID); err != nil {
			return err
		}
		key := [2]string{p.Subject, p.ClientID}
		if seen[key] {
			return errors.New("identity.oidc.principals lists a subject and client twice")
		}
		seen[key] = true
		if len(o.GroupRoles) > 0 && strings.HasPrefix(strings.ToLower(p.ActorID), OIDCGroupActorPrefix) {
			return fmt.Errorf("identity.oidc.principals: actor_id may not start with %q while group_roles is set", OIDCGroupActorPrefix)
		}
	}
	if len(o.GroupRoles) > 0 && workspaceID == "" {
		return errors.New("identity.oidc.group_roles requires workspace.workspace_id: a group-admitted subject is bound to the process workspace")
	}
	if len(o.GroupRoles) > maxGroupMappings {
		return errors.New("identity.oidc.group_roles has too many entries")
	}
	roles := map[string]string{}
	for _, g := range o.GroupRoles {
		if err := validGroupName("identity.oidc.group_roles", g.Group); err != nil {
			return err
		}
		if !validRole(g.Role) {
			return fmt.Errorf("identity.oidc.group_roles: role %q is not agent, curator, or reviewer", g.Role)
		}
		if prev, ok := roles[g.Group]; ok && prev != g.Role {
			return fmt.Errorf("identity.oidc.group_roles maps group %q to two roles", g.Group)
		}
		roles[g.Group] = g.Role
	}
	return validateGroupTags("identity.oidc.group_tags", o.GroupTags)
}

func (p OIDCPrincipal) validate(workspaceID string) error {
	if p.Subject == "" || len(p.Subject) > identityMaxStringField || len(p.ClientID) > identityMaxStringField {
		return errors.New("identity.oidc.principals: subject is required and bounded")
	}
	if err := domain.ValidateWorkspaceID(p.WorkspaceID); err != nil {
		return errors.New("identity.oidc.principals: invalid workspace_id")
	}
	if workspaceID != "" && p.WorkspaceID != workspaceID {
		return errors.New("identity.oidc.principals: workspace_id must be the configured workspace")
	}
	if !domain.ValidClientActorID(p.ActorID) {
		return errors.New("identity.oidc.principals: actor_id is required and must be a stable client actor id")
	}
	if !validRole(p.Role) {
		return fmt.Errorf("identity.oidc.principals: role %q is not agent, curator, or reviewer", p.Role)
	}
	if err := akfsource.ValidateCallerTags(p.AuthzTags); err != nil {
		return fmt.Errorf("identity.oidc.principals: %w", err)
	}
	return nil
}

func validRole(role string) bool {
	switch role {
	case "agent", "curator", "reviewer":
		return true
	}
	return false
}

func validateGroupClaims(field string, claims []string) error {
	if len(claims) > 8 {
		return fmt.Errorf("%s has too many entries", field)
	}
	for _, c := range claims {
		if len(c) > identityMaxGroupClaimNameSize || !claimNamePattern.MatchString(c) {
			return fmt.Errorf("%s: %q is not a claim name", field, c)
		}
	}
	return nil
}

func validGroupName(field, group string) error {
	if group == "" || len(group) > identityMaxStringField || strings.ContainsAny(group, "\x00\n\r") {
		return fmt.Errorf("%s: group is required and bounded", field)
	}
	return nil
}

func validateGroupTags(field string, in []GroupTags) error {
	if len(in) > maxGroupMappings {
		return fmt.Errorf("%s has too many entries", field)
	}
	for _, g := range in {
		if err := validGroupName(field, g.Group); err != nil {
			return err
		}
		if len(g.Tags) == 0 {
			return fmt.Errorf("%s: group %q lists no tags", field, g.Group)
		}
		if err := akfsource.ValidateCallerTags(g.Tags); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

// checkOperator keeps the operator identity apart from OIDC principals.
func (i Identity) checkOperator(id string) error {
	for _, p := range i.OIDC.Principals {
		if p.ActorID == id {
			return errors.New("operator actor id must differ from every oidc principal actor id")
		}
	}
	if len(i.OIDC.GroupRoles) > 0 && strings.HasPrefix(strings.ToLower(id), OIDCGroupActorPrefix) {
		return fmt.Errorf("operator actor id may not start with %q while identity.oidc.group_roles is set", OIDCGroupActorPrefix)
	}
	return nil
}

// checkGroupActorNamespace refuses a configured actor id that could collide
// with a group-admitted OIDC subject: a static token's, a remote MCP
// principal's (mcp.http.auth.principals[].actor_id), stdio.actor_id and
// traces.operator_actor_id. A group-admitted user is named
// OIDCGroupActorPrefix + subject, so it could otherwise share an identity
// with a service principal.
func (i Identity) checkGroupActorNamespace(tokens []Token, mcpPrincipals []MCPPrincipal, stdioActor, traceOperator string, mcpGroupAgents ...string) error {
	if (!i.OIDC.Enabled || len(i.OIDC.GroupRoles) == 0) && len(mcpGroupAgents) == 0 {
		return nil
	}
	reserved := func(id string) bool { return strings.HasPrefix(strings.ToLower(id), OIDCGroupActorPrefix) }
	for _, t := range tokens {
		if reserved(t.ActorID) {
			return fmt.Errorf("token actor id may not start with %q while identity.oidc.group_roles is set", OIDCGroupActorPrefix)
		}
	}
	for _, p := range mcpPrincipals {
		if reserved(p.ActorID) {
			return fmt.Errorf("mcp.http.auth.principals actor id may not start with %q while identity.oidc.group_roles is set", OIDCGroupActorPrefix)
		}
	}
	if reserved(stdioActor) {
		return fmt.Errorf("stdio.actor_id may not start with %q while identity.oidc.group_roles is set", OIDCGroupActorPrefix)
	}
	if reserved(traceOperator) {
		return fmt.Errorf("traces.operator_actor_id may not start with %q while identity.oidc.group_roles is set", OIDCGroupActorPrefix)
	}
	return nil
}

// Window parses the optional not_before and expires_at bounds. A zero time
// means no bound.
func (t Token) Window() (notBefore, expires time.Time, err error) {
	if t.NotBefore != "" {
		if notBefore, err = time.Parse(time.RFC3339, t.NotBefore); err != nil {
			return time.Time{}, time.Time{}, errors.New("token not_before must be RFC 3339")
		}
	}
	if t.ExpiresAt != "" {
		if expires, err = time.Parse(time.RFC3339, t.ExpiresAt); err != nil {
			return time.Time{}, time.Time{}, errors.New("token expires_at must be RFC 3339")
		}
	}
	if !notBefore.IsZero() && !expires.IsZero() && !notBefore.Before(expires) {
		return time.Time{}, time.Time{}, errors.New("token not_before must be before expires_at")
	}
	return notBefore, expires, nil
}

// checkTokenWindow validates the token's validity window and warns, outside
// dev, about a token that never expires or has already expired.
func checkTokenWindow(t Token, dev bool, warnings *[]string) error {
	_, expires, err := t.Window()
	if err != nil {
		return fmt.Errorf("token for %s/%s: %w", t.WorkspaceID, t.Role, err)
	}
	switch {
	case !expires.IsZero() && !expires.After(time.Now()):
		*warnings = append(*warnings, fmt.Sprintf("token for %s/%s expired at %s and is refused", t.WorkspaceID, t.Role, t.ExpiresAt))
	case expires.IsZero() && !dev:
		*warnings = append(*warnings, fmt.Sprintf("token for %s/%s has no expires_at: it is valid until it is removed and the process restarts", t.WorkspaceID, t.Role))
	}
	return nil
}

// separateAudiences refuses a configuration in which the control API (/v1)
// and the remote MCP endpoint accept tokens from the same issuer for the same
// audience. /v1 gates on role only; MCP also enforces a scope per tool. With a
// shared issuer and audience, a token an operator limited to knowledge:read
// for MCP would be accepted on /v1 with every right of its role. Give /v1 its
// own audience (identity.oidc.audience).
func separateAudiences(id Identity, mcp MCPHTTP) error {
	if !id.OIDC.Enabled || !mcp.Enabled || mcp.Auth.Mode != MCPAuthOAuth {
		return nil
	}
	sameIssuer := strings.TrimRight(id.OIDC.Issuer, "/") == strings.TrimRight(mcp.Auth.Issuer, "/")
	if sameIssuer && id.OIDC.Audience == mcp.AudienceValue() {
		return errors.New("identity.oidc and mcp.http.auth share issuer and audience: an MCP token limited by scope would be accepted on /v1 with full role rights; set identity.oidc.audience to a value issued only for the control API")
	}
	return nil
}
