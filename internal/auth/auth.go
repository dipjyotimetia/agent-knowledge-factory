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

// Principal is the authenticated caller. AuthzTags, when set, narrow source
// objects that carry tags. Empty means the workspace reader.
type Principal struct {
	WorkspaceID string
	Role        string
	ActorID     string
	AuthzTags   []string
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
}

// Authenticator stores only SHA-256 digests of bearer tokens. It compares a
// presented digest with every entry and keeps the first match.
type Authenticator struct {
	entries []tokenEntry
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
		entries = append(entries, tokenEntry{
			digest:    digest,
			principal: Principal{WorkspaceID: token.WorkspaceID, Role: token.Role, ActorID: token.ActorID, AuthzTags: append([]string(nil), token.AuthzTags...)},
		})
	}
	return &Authenticator{entries: entries}, nil
}

// Authenticate returns the principal for a raw bearer token. Every stored
// digest is compared. The loop does not return on the first match.
func (a *Authenticator) Authenticate(presented string) (Principal, bool) {
	sum := sha256.Sum256([]byte(presented))
	var found Principal
	matched := 0
	for i := range a.entries {
		eq := subtle.ConstantTimeCompare(a.entries[i].digest[:], sum[:])
		if eq == 1 && matched == 0 {
			found = a.entries[i].principal
		}
		matched |= eq
	}
	if matched == 0 {
		return Principal{}, false
	}
	return found, true
}

// Middleware requires Authorization: Bearer <token>.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		scheme, value, ok := strings.Cut(header, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || value == "" {
			unauthenticated(w)
			return
		}
		principal, ok := a.Authenticate(value)
		if !ok {
			unauthenticated(w)
			return
		}
		ctx := context.WithValue(r.Context(), principalKey{}, principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// unauthenticated answers 401 in the V2 error shape. The legacy "error" field
// is kept for clients that read it. The message never echoes the credential.
func unauthenticated(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	id := w.Header().Get("X-Request-ID")
	if id == "" {
		id = uuid.NewString()
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code": "unauthenticated", "message": "authentication required", "error": "authentication required", "request_id": id,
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
