// Package auth authenticates bearer tokens to a single workspace and role.
// A token never grants access to a second workspace.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/google/uuid"
)

// Roles that the control API understands. None of them may merge a pull request.
const (
	RoleAgent    = "agent"
	RoleCurator  = "curator"
	RoleReviewer = "reviewer"
)

// Roles lists every control API role.
func Roles() []string { return []string{RoleAgent, RoleCurator, RoleReviewer} }

// Principal is the authenticated caller. AuthzTags, when set, narrow source
// objects that carry tags. Empty means the workspace reader.
type Principal struct {
	WorkspaceID string
	Role        string
	ActorID     string
	AuthzTags   []string
}

// Actor names the principal for an audit record or a quota: its actor id,
// or "role:<role>" for a credential without one.
func (p Principal) Actor() string {
	if p.ActorID == "" {
		return "role:" + p.Role
	}
	return p.ActorID
}

// RateKey is the per-actor quota and in-flight key, workspace/actor. The /v1
// API and the remote MCP endpoint share one limiter, so both must build the
// key here: one actor then has one budget across both surfaces.
func (p Principal) RateKey() string {
	return p.WorkspaceID + "/" + p.Actor()
}

type principalKey struct{}

// FromContext returns the principal stored by Middleware.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

type tokenEntry struct {
	digest    [32]byte
	principal Principal
	notBefore time.Time
	expires   time.Time
}

// Authenticator stores only SHA-256 digests of bearer tokens. It compares a
// presented digest with every entry and keeps the first match. A token outside
// its configured not_before/expires_at window is refused.
type Authenticator struct {
	entries []tokenEntry
	now     func() time.Time
}

// New builds an authenticator. Empty token lists are allowed; every request
// then fails authentication. The raw token is not retained.
func New(tokens []config.Token) (*Authenticator, error) {
	seen := map[[32]byte]struct{}{}
	entries := make([]tokenEntry, 0, len(tokens))
	for _, token := range tokens {
		if token.ActorID != "" && !domain.ValidClientActorID(token.ActorID) {
			return nil, errors.New("invalid token actor id")
		}
		if token.Token == "" {
			return nil, errors.New("empty token")
		}
		digest := sha256.Sum256([]byte(token.Token))
		if _, ok := seen[digest]; ok {
			return nil, errors.New("duplicate token")
		}
		seen[digest] = struct{}{}
		if err := domain.ValidateWorkspaceID(token.WorkspaceID); err != nil {
			return nil, err
		}
		notBefore, expires, err := token.Window()
		if err != nil {
			return nil, err
		}
		entries = append(entries, tokenEntry{
			digest:    digest,
			principal: Principal{WorkspaceID: token.WorkspaceID, Role: token.Role, ActorID: token.ActorID, AuthzTags: append([]string(nil), token.AuthzTags...)},
			notBefore: notBefore,
			expires:   expires,
		})
	}
	return &Authenticator{entries: entries, now: time.Now}, nil
}

// Authenticate returns the principal for a raw bearer token. Every stored
// digest is compared. The loop does not return on the first match.
func (a *Authenticator) Authenticate(presented string) (Principal, bool) {
	if a == nil {
		return Principal{}, false
	}
	sum := sha256.Sum256([]byte(presented))
	var found *tokenEntry
	matched := 0
	for i := range a.entries {
		eq := subtle.ConstantTimeCompare(a.entries[i].digest[:], sum[:])
		if eq == 1 && matched == 0 {
			found = &a.entries[i]
		}
		matched |= eq
	}
	if matched == 0 || found == nil {
		return Principal{}, false
	}
	now := a.now()
	if (!found.notBefore.IsZero() && now.Before(found.notBefore)) || (!found.expires.IsZero() && !now.Before(found.expires)) {
		return Principal{}, false
	}
	return found.principal, true
}

// Middleware requires Authorization: Bearer <token> and accepts only the
// static tokens.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return RequestAuthenticator{Static: a}.Middleware(next)
}

// RequestAuthenticator authenticates a control API request. A static token is
// tried first; when it does not match and Bearer is set, the token is verified
// as an OIDC access token. Either way the principal comes only from
// configuration, never from the request.
type RequestAuthenticator struct {
	Static *Authenticator
	Bearer BearerVerifier
	// OnReject, when set, is told the stable reason of an OIDC rejection.
	OnReject func(reason string)
}

// Middleware requires Authorization: Bearer <token>.
func (c RequestAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		scheme, value, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || value == "" {
			unauthenticated(w)
			return
		}
		principal, ok := c.Static.Authenticate(value)
		if !ok && c.Bearer != nil {
			verified, err := c.Bearer.VerifyBearer(r.Context(), value)
			switch {
			case err == nil:
				principal, ok = verified.Principal, true
			case errors.Is(err, ErrAuthUnavailable):
				c.reject(err)
				authUnavailable(w)
				return
			default:
				c.reject(err)
			}
		}
		if !ok {
			unauthenticated(w)
			return
		}
		ctx := context.WithValue(r.Context(), principalKey{}, principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (c RequestAuthenticator) reject(err error) {
	if c.OnReject != nil {
		c.OnReject(Reason(err))
	}
}

// unauthenticated answers 401 in the coded error shape. The message never
// echoes the credential.
func unauthenticated(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeAuthError(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
}

// authUnavailable answers 503 when the identity provider's keys cannot be
// loaded. The request is refused, never let through.
func authUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeAuthError(w, http.StatusServiceUnavailable, "auth_unavailable", "authorization is temporarily unavailable")
}

func writeAuthError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	id := w.Header().Get("X-Request-ID")
	if id == "" {
		id = uuid.NewString()
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code": code, "message": message, "request_id": id,
	})
}

// RequireWorkspace rejects a caller-supplied workspace id that does not match
// the authenticated principal. An empty supplied id means "use the principal".
func RequireWorkspace(principal Principal, supplied string) error {
	if supplied == "" {
		return nil
	}
	if err := domain.ValidateWorkspaceID(supplied); err != nil {
		return err
	}
	if supplied != principal.WorkspaceID {
		return errors.New("workspace does not match credential")
	}
	return nil
}
