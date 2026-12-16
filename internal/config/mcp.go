package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// MCP configures the remote MCP transport. Stdio stays under Stdio. The
// remote transport is off unless HTTP.Enabled is set, and it refuses to start
// when authentication, TLS or origin configuration is missing or unsafe.
type MCP struct {
	HTTP MCPHTTP `yaml:"http"`
}

// MCP auth modes. static_bearer is the existing control-API token list and is
// a development mode. It is not an OAuth 2.1 resource-server profile.
const (
	MCPAuthOAuth       = "oauth"
	MCPAuthStaticToken = "static_bearer"
	MCPTLSServer       = "server"
	MCPTLSProxy        = "proxy"
)

// MCP remote limits. A configured value can lower a default and can never
// exceed the ceiling.
const (
	MCPDefaultMaxRequestBytes  = 1 << 20
	MCPMaxRequestBytes         = 4 << 20
	MCPDefaultToolCallsPerMin  = 300
	MCPMaxToolCallsPerMin      = 6000
	MCPDefaultConcurrentCalls  = 10
	MCPMaxConcurrentCalls      = 100
	MCPDefaultRequestTimeout   = 30 * time.Second
	MCPMaxRequestTimeout       = 5 * time.Minute
	MCPDefaultClockSkew        = 30 * time.Second
	MCPMaxClockSkew            = 5 * time.Minute
	MCPDefaultJWKSMinRefresh   = time.Minute
	MCPMaxPrincipals           = 1000
	mcpMaxStringField          = 256
	mcpDefaultJWKSMaxStaleness = time.Hour
)

// MCPHTTP is the Streamable HTTP endpoint at /mcp. It is mounted on the same
// HTTP server as the control API.
type MCPHTTP struct {
	Enabled bool `yaml:"enabled"`
	// PublicURL is the canonical https origin clients use, for example
	// https://akf.example.com. The MCP resource identifier is PublicURL + /mcp.
	PublicURL string `yaml:"public_url"`
	// AllowedOrigins lists exact Origin values a browser-based client may send.
	// A request with no Origin header (a non-browser client) is allowed. A
	// wildcard is never accepted.
	AllowedOrigins []string `yaml:"allowed_origins"`
	// AllowedHosts lists accepted Host header values. It defaults to the host
	// of PublicURL, which is the DNS-rebinding defence.
	AllowedHosts       []string `yaml:"allowed_hosts"`
	MaxRequestBytes    int      `yaml:"max_request_bytes"`
	ToolCallsPerMinute int      `yaml:"tool_calls_per_minute"`
	MaxConcurrentCalls int      `yaml:"max_concurrent_calls"`
	RequestTimeout     string   `yaml:"request_timeout"`
	TLS                MCPTLS   `yaml:"tls"`
	Auth               MCPAuth  `yaml:"auth"`
}

// MCPTLS says where TLS terminates. Mode server terminates it in factoryd with
// CertFile and KeyFile. Mode proxy trusts a reverse proxy that terminates TLS:
// only a connection from TrustedProxies is believed, and only for the single
// fact that the original request used https.
type MCPTLS struct {
	Mode           string   `yaml:"mode"`
	CertFile       string   `yaml:"cert_file"`
	KeyFile        string   `yaml:"key_file"`
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// MCPAuth selects how a bearer token is verified. Mode oauth validates a JWT
// access token issued by an external authorization server. This service is a
// resource server only: it has no identity provider and no client registration.
type MCPAuth struct {
	Mode string `yaml:"mode"`
	// Issuer is the exact iss claim and the authorization server advertised in
	// the protected resource metadata. It must be https.
	Issuer string `yaml:"issuer"`
	// Audience is the exact aud value a token must carry. It defaults to the
	// resource identifier (PublicURL + /mcp).
	Audience string `yaml:"audience"`
	// JWKSURL is the issuer's key set. Only this URL is fetched, redirects are
	// not followed and the response is size bounded.
	JWKSURL    string   `yaml:"jwks_url"`
	Algorithms []string `yaml:"algorithms"`
	ClockSkew  string   `yaml:"clock_skew"`
	// Principals is the allowlist that maps a verified subject (and optional
	// client) to a workspace, actor and role. A token whose subject is not
	// listed is rejected however valid it is.
	Principals []MCPPrincipal `yaml:"principals"`
	// GroupClaims and GroupTags add authz tags to a verified principal for
	// each mapped IdP group, as identity.oidc does for /v1. Unknown groups
	// grant nothing. GroupClaims defaults to ["groups"].
	GroupClaims []string    `yaml:"group_claims"`
	GroupTags   []GroupTags `yaml:"group_tags"`
	// GroupAgents admits a verified subject that is not in Principals when
	// one of its groups is listed here: it becomes an agent of the configured
	// workspace with the actor id OIDCGroupActorPrefix + subject and the
	// scopes its token carries. A new agent then needs a group membership in
	// the identity provider, not a config change and a restart.
	GroupAgents []string `yaml:"group_agents"`
}

// AgentRoleMap returns GroupAgents as group -> agent role, the shape the
// verifier reads.
func (a MCPAuth) AgentRoleMap() map[string]string {
	if len(a.GroupAgents) == 0 {
		return nil
	}
	out := make(map[string]string, len(a.GroupAgents))
	for _, g := range a.GroupAgents {
		out[g] = "agent"
	}
	return out
}

// Claims returns the group claim names, defaulting to "groups".
func (a MCPAuth) Claims() []string { return OIDC{GroupClaims: a.GroupClaims}.Claims() }

// MCPPrincipal binds a verified external identity to the same actor contract
// as a static token. Scopes optionally narrows what the token may be granted.
type MCPPrincipal struct {
	Subject     string   `yaml:"subject"`
	ClientID    string   `yaml:"client_id"`
	WorkspaceID string   `yaml:"workspace_id"`
	ActorID     string   `yaml:"actor_id"`
	Role        string   `yaml:"role"`
	Scopes      []string `yaml:"scopes"`
	// AuthzTags narrow this principal the same way as a bearer token.
	AuthzTags []string `yaml:"authz_tags,omitempty"`
}

// mcpScopes are the OAuth scope names a principal's scopes may list. The
// scopes themselves (auth.ScopeKnowledgeRead and the others) belong to
// internal/auth, which config may not import; TestMCPScopesMatchAuth keeps
// this list equal to auth.Scopes().
var mcpScopes = []string{"knowledge:read", "knowledge:report", "experience:write"}

// ResourcePath is where the MCP endpoint is mounted.
const MCPResourcePath = "/mcp"

// Resource is the MCP resource identifier clients use as the token audience.
func (h MCPHTTP) Resource() string {
	return strings.TrimRight(h.PublicURL, "/") + MCPResourcePath
}

// AudienceValue is the audience a token must carry.
func (h MCPHTTP) AudienceValue() string {
	if h.Auth.Audience != "" {
		return h.Auth.Audience
	}
	return h.Resource()
}

// MaxBytes is the request body ceiling.
func (h MCPHTTP) MaxBytes() int64 {
	return int64(clampDefault(h.MaxRequestBytes, MCPDefaultMaxRequestBytes, MCPMaxRequestBytes))
}

// CallsPerMinute is the per-actor tool-call quota.
func (h MCPHTTP) CallsPerMinute() int {
	return clampDefault(h.ToolCallsPerMinute, MCPDefaultToolCallsPerMin, MCPMaxToolCallsPerMin)
}

// ConcurrentCalls is the per-actor in-flight tool-call limit.
func (h MCPHTTP) ConcurrentCalls() int {
	return clampDefault(h.MaxConcurrentCalls, MCPDefaultConcurrentCalls, MCPMaxConcurrentCalls)
}

// Timeout is the per-request deadline.
func (h MCPHTTP) Timeout() time.Duration {
	if d, err := time.ParseDuration(h.RequestTimeout); err == nil && d >= time.Second && d <= MCPMaxRequestTimeout {
		return d
	}
	return MCPDefaultRequestTimeout
}

// Skew is the tolerated clock difference for token expiry.
func (a MCPAuth) Skew() time.Duration {
	if d, err := time.ParseDuration(a.ClockSkew); err == nil && d >= 0 && d <= MCPMaxClockSkew {
		return d
	}
	return MCPDefaultClockSkew
}

// Hosts returns the accepted Host header values.
func (h MCPHTTP) Hosts() []string {
	if len(h.AllowedHosts) > 0 {
		return h.AllowedHosts
	}
	if u, err := url.Parse(h.PublicURL); err == nil && u.Host != "" {
		return []string{u.Host}
	}
	return nil
}

// TrustedProxyPrefixes parses TLS.TrustedProxies.
func (t MCPTLS) TrustedProxyPrefixes() ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, raw := range t.TrustedProxies {
		if prefix, err := netip.ParsePrefix(raw); err == nil {
			out = append(out, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, fmt.Errorf("mcp.http.tls.trusted_proxies: %q is not an address or CIDR", raw)
		}
		out = append(out, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
	}
	return out, nil
}

var oauthAlgorithms = map[string]bool{"RS256": true, "ES256": true, "EdDSA": true}

// OAuthAlgorithms returns the accepted signing algorithms, defaulting to the
// asymmetric set. HS* and none are never accepted.
func (a MCPAuth) OAuthAlgorithms() []string {
	if len(a.Algorithms) == 0 {
		return []string{"RS256", "ES256"}
	}
	return a.Algorithms
}

// Validate fails closed. dev reports AKF_DEV. workspaceID is the process
// workspace, which every principal must belong to when it is set. Nothing is
// checked while the endpoint is disabled.
func (h MCPHTTP) Validate(dev bool, workspaceID string) error {
	if !h.Enabled {
		return nil
	}
	public, err := url.Parse(h.PublicURL)
	if err != nil || h.PublicURL == "" || public.Host == "" || public.User != nil || public.RawQuery != "" || public.Fragment != "" ||
		(public.Path != "" && public.Path != "/") {
		return errors.New("mcp.http.public_url must be an origin such as https://akf.example.com")
	}
	switch {
	case public.Scheme == "https":
	case public.Scheme == "http" && dev && isLoopbackHost(public.Hostname()):
	default:
		return errors.New("mcp.http.public_url must be https; plain http is accepted only for a loopback host under AKF_DEV=1")
	}
	for _, origin := range h.AllowedOrigins {
		if err := validOrigin(origin); err != nil {
			return err
		}
	}
	for _, host := range h.AllowedHosts {
		if host == "" || strings.ContainsAny(host, "*/@ ") {
			return errors.New("mcp.http.allowed_hosts entries must be exact host or host:port values")
		}
	}
	if h.MaxRequestBytes < 0 || h.ToolCallsPerMinute < 0 || h.MaxConcurrentCalls < 0 {
		return errors.New("mcp.http limits must not be negative")
	}
	if h.RequestTimeout != "" {
		if d, err := time.ParseDuration(h.RequestTimeout); err != nil || d < time.Second || d > MCPMaxRequestTimeout {
			return errors.New("mcp.http.request_timeout must be between 1s and 5m")
		}
	}
	if err := h.validateTLS(dev, public.Scheme); err != nil {
		return err
	}
	return h.validateAuth(dev, workspaceID)
}

func (h MCPHTTP) validateTLS(dev bool, scheme string) error {
	switch h.TLS.Mode {
	case MCPTLSServer:
		if h.TLS.CertFile == "" || h.TLS.KeyFile == "" {
			return errors.New("mcp.http.tls.mode server needs cert_file and key_file")
		}
	case MCPTLSProxy:
		prefixes, err := h.TLS.TrustedProxyPrefixes()
		if err != nil {
			return err
		}
		if len(prefixes) == 0 {
			return errors.New("mcp.http.tls.mode proxy needs trusted_proxies: forwarded headers are never trusted from an unknown peer")
		}
	case "":
		if !dev || scheme != "http" {
			return errors.New("mcp.http.tls.mode is required: set server (factoryd terminates TLS) or proxy (a trusted reverse proxy does)")
		}
	default:
		return errors.New("mcp.http.tls.mode must be server or proxy")
	}
	return nil
}

func (h MCPHTTP) validateAuth(dev bool, workspaceID string) error {
	a := h.Auth
	switch a.Mode {
	case MCPAuthStaticToken:
		if !dev {
			return errors.New("mcp.http.auth.mode static_bearer is a development mode and needs AKF_DEV=1; use oauth in production")
		}
		return nil
	case MCPAuthOAuth:
	case "":
		return errors.New("mcp.http.auth.mode is required: oauth (production) or static_bearer (AKF_DEV=1 only)")
	default:
		return errors.New("mcp.http.auth.mode must be oauth or static_bearer")
	}
	if err := validAuthURL("mcp.http.auth.issuer", a.Issuer, dev); err != nil {
		return err
	}
	if err := validAuthURL("mcp.http.auth.jwks_url", a.JWKSURL, dev); err != nil {
		return err
	}
	for _, alg := range a.Algorithms {
		if !oauthAlgorithms[alg] {
			return fmt.Errorf("mcp.http.auth.algorithms: %q is not accepted (use RS256, ES256 or EdDSA)", alg)
		}
	}
	if a.ClockSkew != "" {
		if d, err := time.ParseDuration(a.ClockSkew); err != nil || d < 0 || d > MCPMaxClockSkew {
			return errors.New("mcp.http.auth.clock_skew must be between 0 and 5m")
		}
	}
	if a.Audience != "" && len(a.Audience) > mcpMaxStringField {
		return errors.New("mcp.http.auth.audience is too long")
	}
	if len(a.Principals) == 0 && len(a.GroupAgents) == 0 {
		return errors.New("mcp.http.auth.principals or group_agents is required: a verified subject is mapped to a workspace and actor only through them")
	}
	if len(a.GroupAgents) > MCPMaxPrincipals {
		return errors.New("mcp.http.auth.group_agents has too many entries")
	}
	for _, g := range a.GroupAgents {
		if err := validGroupName("mcp.http.auth.group_agents", g); err != nil {
			return err
		}
	}
	if len(a.Principals) > MCPMaxPrincipals {
		return errors.New("mcp.http.auth.principals has too many entries")
	}
	if err := validateGroupClaims("mcp.http.auth.group_claims", a.GroupClaims); err != nil {
		return err
	}
	if err := validateGroupTags("mcp.http.auth.group_tags", a.GroupTags); err != nil {
		return err
	}
	seen := map[[2]string]bool{}
	for _, p := range a.Principals {
		if err := p.validate(workspaceID); err != nil {
			return err
		}
		key := [2]string{p.Subject, p.ClientID}
		if seen[key] {
			return errors.New("mcp.http.auth.principals lists a subject and client twice")
		}
		seen[key] = true
	}
	return nil
}

func (p MCPPrincipal) validate(workspaceID string) error {
	if p.Subject == "" || len(p.Subject) > mcpMaxStringField || len(p.ClientID) > mcpMaxStringField {
		return errors.New("mcp.http.auth.principals: subject is required and bounded")
	}
	if err := domain.ValidateWorkspaceID(p.WorkspaceID); err != nil {
		return errors.New("mcp.http.auth.principals: invalid workspace_id")
	}
	if workspaceID != "" && p.WorkspaceID != workspaceID {
		return errors.New("mcp.http.auth.principals: workspace_id must be the configured workspace")
	}
	if !domain.ValidClientActorID(p.ActorID) {
		return errors.New("mcp.http.auth.principals: actor_id is required and must be a stable client actor id")
	}
	if p.Role != "agent" {
		return errors.New("mcp.http.auth.principals: role must be agent: the MCP surface has no curator or reviewer tool")
	}
	for _, scope := range p.Scopes {
		if !slices.Contains(mcpScopes, scope) {
			return fmt.Errorf("mcp.http.auth.principals: unknown scope %q", scope)
		}
	}
	if err := akfsource.ValidateCallerTags(p.AuthzTags); err != nil {
		return fmt.Errorf("mcp.http.auth.principals: %w", err)
	}
	return nil
}

func validAuthURL(field, raw string, dev bool) error {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%s must be an https URL", field)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && dev && isLoopbackHost(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("%s must be an https URL (plain http only for a loopback host under AKF_DEV=1)", field)
}

func validOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil || origin == "*" || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || strings.Contains(origin, "*") {
		return fmt.Errorf("mcp.http.allowed_origins: %q must be an exact origin such as https://app.example.com, never a wildcard", origin)
	}
	if strings.HasSuffix(origin, "/") {
		return fmt.Errorf("mcp.http.allowed_origins: %q must not end with a slash", origin)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// MaxJWKSStaleness bounds how long cached keys are used after a failed refresh.
func MaxJWKSStaleness() time.Duration { return mcpDefaultJWKSMaxStaleness }
