package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

// maxTokenBytes bounds a bearer token before it is parsed.
const maxTokenBytes = 8 << 10

// OAuthConfig configures the resource-server side of the MCP authorization
// profile. This service validates tokens an external authorization server
// issued for it. It is not an identity provider and it never forwards a token.
type OAuthConfig struct {
	Issuer     string
	Audience   string
	JWKSURL    string
	Algorithms []string
	ClockSkew  time.Duration
	Principals []config.MCPPrincipal
	// GroupClaims names the claims read as IdP groups. Empty reads none.
	GroupClaims []string
	// GroupTags adds authz tags for each mapped group. An unmapped group
	// grants nothing; a claim value is never used as a tag directly.
	GroupTags map[string][]string
	// GroupRoles admits a subject absent from Principals when its groups map
	// to exactly one role. It needs GroupWorkspace.
	GroupRoles     map[string]string
	GroupWorkspace string
	// AllowInsecureHTTP permits an http key set URL. It is for tests and
	// AKF_DEV=1 only.
	AllowInsecureHTTP bool
	HTTPClient        *http.Client
	Now               func() time.Time
	KeyTTL            time.Duration
	MinRefresh        time.Duration
	MaxStale          time.Duration
}

// OAuthVerifier verifies JWT access tokens: signature against the issuer's key
// set, issuer, audience, expiry, then maps the verified subject (and client)
// to a workspace, actor and role through the configured allowlist.
type OAuthVerifier struct {
	cfg    OAuthConfig
	parser *jwt.Parser
	keys   *keySet
	now    func() time.Time
}

// NewOAuthVerifier validates the configuration and builds the verifier. It
// does not contact the issuer.
func NewOAuthVerifier(cfg OAuthConfig) (*OAuthVerifier, error) {
	if cfg.Issuer == "" || cfg.Audience == "" || cfg.JWKSURL == "" {
		return nil, errors.New("oauth verifier needs issuer, audience and jwks url")
	}
	if err := requireHTTPS(cfg.Issuer, cfg.AllowInsecureHTTP); err != nil {
		return nil, errors.New("oauth issuer must be https")
	}
	if err := requireHTTPS(cfg.JWKSURL, cfg.AllowInsecureHTTP); err != nil {
		return nil, errors.New("oauth jwks url must be https")
	}
	if len(cfg.Principals) == 0 && (len(cfg.GroupRoles) == 0 || cfg.GroupWorkspace == "") {
		return nil, errors.New("oauth verifier needs a principal allowlist or group roles")
	}
	algs := cfg.Algorithms
	if len(algs) == 0 {
		algs = []string{"RS256", "ES256"}
	}
	for _, alg := range algs {
		switch alg {
		case "RS256", "ES256", "EdDSA":
		default:
			return nil, errors.New("oauth algorithm is not accepted")
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = noRedirectClient()
	}
	ttl, refresh, stale := cfg.KeyTTL, cfg.MinRefresh, cfg.MaxStale
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if refresh <= 0 {
		refresh = config.MCPDefaultJWKSMinRefresh
	}
	if stale <= 0 {
		stale = config.MaxJWKSStaleness()
	}
	v := &OAuthVerifier{cfg: cfg, now: now, keys: newKeySet(cfg.JWKSURL, client, now, ttl, refresh, stale)}
	v.cfg.Algorithms = algs
	v.parser = jwt.NewParser(
		jwt.WithValidMethods(algs),
		jwt.WithIssuer(cfg.Issuer),
		jwt.WithAudience(cfg.Audience),
		jwt.WithLeeway(cfg.ClockSkew),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithTimeFunc(now),
	)
	return v, nil
}

// Ready reports whether the key set has been loaded recently enough to verify.
func (v *OAuthVerifier) Ready() bool { return v.keys.ready() }

// VerifyBearer implements BearerVerifier.
func (v *OAuthVerifier) VerifyBearer(ctx context.Context, raw string) (Verified, error) {
	if raw == "" || len(raw) > maxTokenBytes || strings.Count(raw, ".") != 2 {
		return Verified{}, invalid("malformed")
	}
	claims := jwt.MapClaims{}
	token, err := v.parser.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		key, keyAlg, err := v.keys.lookup(ctx, kid)
		if err != nil {
			return nil, err
		}
		if keyAlg != "" && keyAlg != t.Method.Alg() {
			return nil, errUnknownKey // a key bound to another algorithm is not this token's key
		}
		return key, nil
	})
	if err != nil || token == nil || !token.Valid {
		return Verified{}, classify(err)
	}
	subject, _ := claims["sub"].(string)
	if subject == "" || len(subject) > 256 {
		return Verified{}, invalid("subject")
	}
	client := claimString(claims, "client_id")
	if client == "" {
		client = claimString(claims, "azp")
	}
	groups := claimGroups(claims, v.cfg.GroupClaims)
	mapped, ok := v.lookupPrincipal(subject, client)
	if !ok {
		if mapped, err = v.groupPrincipal(subject, groups); err != nil {
			return Verified{}, err
		}
	}
	tags, ok := v.mergeTags(mapped.AuthzTags, groups)
	if !ok {
		return Verified{}, invalid("too_many_tags")
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return Verified{}, invalid("expired")
	}
	return Verified{
		Principal: Principal{WorkspaceID: mapped.WorkspaceID, Role: mapped.Role, ActorID: mapped.ActorID, AuthzTags: tags},
		Scopes:    grant(tokenScopes(claims), mapped.Scopes),
		Subject:   subject,
		Expires:   exp.Time,
	}, nil
}

func classify(err error) error {
	switch {
	case errors.Is(err, errJWKSUnavailable):
		return unavailable("jwks_unavailable")
	case errors.Is(err, errUnknownKey):
		return invalid("unknown_key")
	case errors.Is(err, jwt.ErrTokenExpired):
		return invalid("expired")
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return invalid("audience")
	case errors.Is(err, jwt.ErrTokenInvalidIssuer):
		return invalid("issuer")
	case errors.Is(err, jwt.ErrTokenSignatureInvalid):
		return invalid("signature")
	case errors.Is(err, jwt.ErrTokenUsedBeforeIssued), errors.Is(err, jwt.ErrTokenNotValidYet):
		return invalid("not_yet_valid")
	case errors.Is(err, jwt.ErrTokenMalformed):
		return invalid("malformed")
	}
	return invalid("rejected")
}

// lookupPrincipal prefers an entry that names the client over one that names
// only the subject.
func (v *OAuthVerifier) lookupPrincipal(subject, client string) (config.MCPPrincipal, bool) {
	var fallback *config.MCPPrincipal
	for i := range v.cfg.Principals {
		p := &v.cfg.Principals[i]
		if p.Subject != subject {
			continue
		}
		if p.ClientID != "" {
			if p.ClientID == client {
				return *p, true
			}
			continue
		}
		fallback = p
	}
	if fallback != nil {
		return *fallback, true
	}
	return config.MCPPrincipal{}, false
}

func claimString(claims jwt.MapClaims, name string) string {
	s, _ := claims[name].(string)
	if len(s) > 256 {
		return ""
	}
	return s
}

// tokenScopes reads the scope claim (RFC 9068 "scope", or "scp" as a string or
// an array).
func tokenScopes(claims jwt.MapClaims) []string {
	var out []string
	if s, ok := claims["scope"].(string); ok {
		out = append(out, strings.Fields(s)...)
	}
	switch scp := claims["scp"].(type) {
	case string:
		out = append(out, strings.Fields(scp)...)
	case []any:
		for _, item := range scp {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// grant keeps only scopes this service understands, then narrows them to the
// allowlist entry when it lists scopes. An unknown scope never grants anything.
func grant(token, allowed []string) []string {
	var out []string
	for _, scope := range config.MCPScopes() {
		if !slices.Contains(token, scope) {
			continue
		}
		if len(allowed) > 0 && !slices.Contains(allowed, scope) {
			continue
		}
		out = append(out, scope)
	}
	return out
}

// Warm loads the key set once at startup so readiness reflects it. A failure
// is not fatal: the verifier keeps failing closed and retries on the next
// token, at most once per minimum refresh interval.
func (v *OAuthVerifier) Warm(ctx context.Context) error {
	_, _, err := v.keys.lookup(ctx, "warm-up")
	if errors.Is(err, errJWKSUnavailable) {
		return err
	}
	return nil
}
