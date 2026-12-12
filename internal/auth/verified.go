package auth

import (
	"context"
	"errors"
	"slices"
	"time"
)

// MCP scopes. A tool needs the scope that names its capability. A token scope
// this service does not know grants nothing.
const (
	ScopeKnowledgeRead   = "knowledge:read"
	ScopeKnowledgeReport = "knowledge:report"
	ScopeExperienceWrite = "experience:write"
)

// Scopes lists the scopes this service understands, in the order a granted
// credential reports them.
func Scopes() []string {
	return []string{ScopeKnowledgeRead, ScopeKnowledgeReport, ScopeExperienceWrite}
}

// Verified is a bearer credential that passed verification. Principal is the
// only source of workspace, actor and role for a request. Scopes holds granted
// scopes only: every entry is one this service understands.
type Verified struct {
	Principal Principal
	Scopes    []string
	Subject   string
	Expires   time.Time
}

// HasScope reports whether the credential grants scope.
func (v Verified) HasScope(scope string) bool { return slices.Contains(v.Scopes, scope) }

// BearerVerifier turns a raw bearer token into a Verified credential. An
// error unwraps to ErrInvalidToken when the token is not acceptable and to
// ErrAuthUnavailable when it could not be checked. Neither carries the token.
type BearerVerifier interface {
	VerifyBearer(ctx context.Context, token string) (Verified, error)
}

// Verification failures.
var (
	ErrInvalidToken    = errors.New("invalid token")
	ErrAuthUnavailable = errors.New("authorization is unavailable")
)

// TokenError is a verification failure with a stable, low-cardinality reason
// for logs and counters. It never holds token material.
type TokenError struct {
	Reason string
	kind   error
}

func (e *TokenError) Error() string { return e.kind.Error() + ": " + e.Reason }
func (e *TokenError) Unwrap() error { return e.kind }

func invalid(reason string) error     { return &TokenError{Reason: reason, kind: ErrInvalidToken} }
func unavailable(reason string) error { return &TokenError{Reason: reason, kind: ErrAuthUnavailable} }

// Reason returns the stable reason of a verification error.
func Reason(err error) string {
	if te, ok := errors.AsType[*TokenError](err); ok {
		return te.Reason
	}
	return "unknown"
}

// StaticVerifier adapts the configured static bearer tokens. It exists for
// development and local trusted use. It is not an OAuth 2.1 resource-server
// profile: it has no issuer, audience, expiry or scope in the token. Every
// token grants every MCP scope its role allows.
type StaticVerifier struct{ Authn *Authenticator }

// VerifyBearer implements BearerVerifier.
func (s StaticVerifier) VerifyBearer(_ context.Context, token string) (Verified, error) {
	if s.Authn == nil {
		return Verified{}, invalid("no_static_tokens")
	}
	principal, ok := s.Authn.Authenticate(token)
	if !ok {
		return Verified{}, invalid("unknown_token")
	}
	return Verified{Principal: principal, Scopes: Scopes()}, nil
}
