package auth

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

func TestAuthenticatorBindsWorkspace(t *testing.T) {
	a, err := New([]config.Token{
		{Token: "agent-secret", WorkspaceID: "banking-demo", Role: RoleAgent},
		{Token: "other-secret", WorkspaceID: "other-demo", Role: RoleAgent},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := a.Authenticate("agent-secret")
	if !ok || got.WorkspaceID != "banking-demo" || got.Role != RoleAgent {
		t.Fatalf("principal = %+v ok=%v", got, ok)
	}
	if _, ok := a.Authenticate("agent-secre"); ok {
		t.Fatal("prefix of a token authenticated")
	}
	if err := RequireWorkspace(got, "other-demo"); err == nil {
		t.Fatal("cross-workspace id was accepted")
	}
	if err := RequireWorkspace(got, "banking-demo"); err != nil {
		t.Fatal(err)
	}
}

func TestMiddleware(t *testing.T) {
	a, err := New([]config.Token{{Token: "agent-secret", WorkspaceID: "banking-demo", Role: RoleCurator}})
	if err != nil {
		t.Fatal(err)
	}
	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := FromContext(r.Context())
		if !ok || p.Role != RoleCurator {
			http.Error(w, "missing principal", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	req.Header.Set("Authorization", "Bearer agent-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestAuthenticatorKeepsDigestsOnly(t *testing.T) {
	const secret = "agent-secret-value-not-stored"
	a, err := New([]config.Token{
		{Token: secret, WorkspaceID: "banking-demo", Role: RoleAgent, ActorID: "agent-a"},
		{Token: "another-secret-value-second", WorkspaceID: "other-demo", Role: RoleReviewer, ActorID: "rev-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := a.Authenticate(secret)
	if !ok || got.ActorID != "agent-a" {
		t.Fatalf("match %+v %v", got, ok)
	}
	if _, ok := a.Authenticate("no-such-token"); ok {
		t.Fatal("unknown token matched")
	}
	if stringsContainToken(reflect.ValueOf(a).Elem(), secret) {
		t.Fatal("raw token retained")
	}
}

func stringsContainToken(v reflect.Value, secret string) bool {
	switch v.Kind() {
	case reflect.String:
		return v.String() == secret
	case reflect.Struct:
		for _, field := range v.Fields() {
			if stringsContainToken(field, secret) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if stringsContainToken(v.Index(i), secret) {
				return true
			}
		}
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			return stringsContainToken(v.Elem(), secret)
		}
	}
	return false
}

// The /v1 API and the remote MCP endpoint share one limiter keyed by
// RateKey, so its shape is pinned here.
func TestPrincipalRateKey(t *testing.T) {
	for _, tc := range []struct {
		p          Principal
		actor, key string
	}{
		{Principal{WorkspaceID: "ws", Role: RoleAgent, ActorID: "agent-a"}, "agent-a", "ws/agent-a"},
		{Principal{WorkspaceID: "ws", Role: RoleCurator}, "role:curator", "ws/role:curator"},
	} {
		if got := tc.p.Actor(); got != tc.actor {
			t.Fatalf("Actor() = %q, want %q", got, tc.actor)
		}
		if got := tc.p.RateKey(); got != tc.key {
			t.Fatalf("RateKey() = %q, want %q", got, tc.key)
		}
	}
}
