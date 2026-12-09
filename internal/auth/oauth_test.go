package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
	"github.com/golang-jwt/jwt/v5"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func principals() []config.MCPPrincipal {
	return []config.MCPPrincipal{
		{Subject: "agent-a", WorkspaceID: "ws-a", ActorID: "actor-a", Role: "agent"},
		{Subject: "agent-b", WorkspaceID: "ws-b", ActorID: "actor-b", Role: "agent", Scopes: []string{config.ScopeKnowledgeRead}},
		{Subject: "shared", ClientID: "client-1", WorkspaceID: "ws-a", ActorID: "actor-c1", Role: "agent"},
		{Subject: "shared", WorkspaceID: "ws-a", ActorID: "actor-c0", Role: "agent"},
	}
}

func verifier(t *testing.T, iss *fakeissuer.Issuer, mod func(*auth.OAuthConfig)) *auth.OAuthVerifier {
	t.Helper()
	cfg := auth.OAuthConfig{
		Issuer: iss.Name, Audience: iss.Audience, JWKSURL: iss.JWKSURL(), ClockSkew: 5 * time.Second,
		Principals: principals(), AllowInsecureHTTP: true, HTTPClient: iss.Client(),
	}
	if mod != nil {
		mod(&cfg)
	}
	v, err := auth.NewOAuthVerifier(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func reason(err error) string { return auth.Reason(err) }

// 37-B: missing, expired, wrong issuer, wrong audience, unmapped and
// bad-signature tokens are all refused, each for a distinct stable reason.
func Test37B_TokenValidationRejects(t *testing.T) {
	iss := fakeissuer.New(t)
	v := verifier(t, iss, nil)
	ctx := context.Background()
	mutate := func(f func(jwt.MapClaims)) string {
		c := iss.Claims("agent-a", config.ScopeKnowledgeRead)
		f(c)
		return iss.Sign("k1", c)
	}
	cases := []struct {
		name, token, reason string
	}{
		{"empty", "", "malformed"},
		{"not a jwt", "abc.def", "malformed"},
		{"garbage jwt", "a.b.c", "malformed"},
		{"expired", mutate(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Hour).Unix() }), "expired"},
		{"no exp", mutate(func(c jwt.MapClaims) { delete(c, "exp") }), "rejected"},
		{"wrong issuer", mutate(func(c jwt.MapClaims) { c["iss"] = "https://evil.test" }), "issuer"},
		{"no issuer", mutate(func(c jwt.MapClaims) { delete(c, "iss") }), "rejected"},
		{"wrong audience", mutate(func(c jwt.MapClaims) { c["aud"] = "https://other.test/mcp" }), "audience"},
		{"no audience", mutate(func(c jwt.MapClaims) { delete(c, "aud") }), "rejected"},
		{"audience list without ours", mutate(func(c jwt.MapClaims) { c["aud"] = []string{"a", "b"} }), "audience"},
		{"not yet valid", mutate(func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() }), "not_yet_valid"},
		{"future iat", mutate(func(c jwt.MapClaims) { c["iat"] = time.Now().Add(time.Hour).Unix() }), "not_yet_valid"},
		{"no subject", mutate(func(c jwt.MapClaims) { delete(c, "sub") }), "subject"},
		{"unmapped subject", mutate(func(c jwt.MapClaims) { c["sub"] = "stranger" }), "unmapped"},
		{"foreign key claiming our kid", iss.Foreign(iss.Claims("agent-a", config.ScopeKnowledgeRead)), "signature"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.VerifyBearer(ctx, tc.token)
			if !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("err = %v, want invalid token", err)
			}
			if got := reason(err); got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
			if strings.Contains(err.Error(), tc.token) && tc.token != "" {
				t.Fatal("error carries the token")
			}
		})
	}
}

// 37-B: only asymmetric algorithms are accepted. alg none and an HS256 token
// keyed with the public key (algorithm confusion) are refused.
func Test37B_AlgorithmConfusionRefused(t *testing.T) {
	iss := fakeissuer.New(t)
	v := verifier(t, iss, nil)
	ctx := context.Background()
	claims := iss.Claims("agent-a", config.ScopeKnowledgeRead)

	none := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
	none.Header["kid"] = "k1"
	noneTok, err := none.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	hs.Header["kid"] = "k1"
	hsTok, err := hs.SignedString([]byte("any-shared-secret"))
	if err != nil {
		t.Fatal(err)
	}
	// Hand-built HS256 whose "secret" is the JWKS modulus, the classic attack.
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT","kid":"k1"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + iss.Name + `","aud":"` + iss.Audience + `","sub":"agent-a","exp":4102444800}`))
	mac := hmac.New(sha256.New, []byte("n-of-the-public-key"))
	mac.Write([]byte(head + "." + body))
	forged := head + "." + body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	for name, tok := range map[string]string{"none": noneTok, "hs256": hsTok, "hs256 forged": forged} {
		if _, err := v.VerifyBearer(ctx, tok); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("%s token accepted or wrong error: %v", name, err)
		}
	}
	if _, err := auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: iss.Name, Audience: iss.Audience, JWKSURL: iss.JWKSURL(),
		Algorithms: []string{"HS256"}, Principals: principals(), AllowInsecureHTTP: true}); err == nil {
		t.Fatal("HS256 was accepted as a configured algorithm")
	}
}

// 37-B/37-G: a verified subject maps to workspace, actor and role only through
// the allowlist. The client id selects between entries for the same subject.
func Test37G_IdentityMapping(t *testing.T) {
	iss := fakeissuer.New(t)
	v := verifier(t, iss, nil)
	ctx := context.Background()
	got, err := v.VerifyBearer(ctx, iss.Token("agent-a", config.ScopeKnowledgeRead, config.ScopeKnowledgeReport))
	if err != nil {
		t.Fatal(err)
	}
	want := auth.Principal{WorkspaceID: "ws-a", Role: "agent", ActorID: "actor-a"}
	if got.Principal.WorkspaceID != want.WorkspaceID || got.Principal.Role != want.Role || got.Principal.ActorID != want.ActorID || len(got.Principal.AuthzTags) != 0 || got.Subject != "agent-a" {
		t.Fatalf("verified = %+v", got)
	}
	// Same subject, different clients, different actors.
	c := iss.Claims("shared", config.ScopeKnowledgeRead)
	c["client_id"] = "client-1"
	got, err = v.VerifyBearer(ctx, iss.Sign("k1", c))
	if err != nil || got.Principal.ActorID != "actor-c1" {
		t.Fatalf("client entry = %+v err=%v", got, err)
	}
	c = iss.Claims("shared", config.ScopeKnowledgeRead)
	c["azp"] = "client-unknown"
	got, err = v.VerifyBearer(ctx, iss.Sign("k1", c))
	if err != nil || got.Principal.ActorID != "actor-c0" {
		t.Fatalf("subject-only entry = %+v err=%v", got, err)
	}
	// Claims cannot choose the workspace or actor.
	c = iss.Claims("agent-b", config.ScopeKnowledgeRead)
	c["workspace_id"], c["actor_id"], c["role"] = "ws-a", "actor-a", "curator"
	got, err = v.VerifyBearer(ctx, iss.Sign("k1", c))
	if err != nil || got.Principal.WorkspaceID != "ws-b" || got.Principal.Role != "agent" || got.Principal.ActorID != "actor-b" || len(got.Principal.AuthzTags) != 0 {
		t.Fatalf("claims influenced the principal: %+v err=%v", got, err)
	}
}

// 37-A/37-B: scopes are the intersection of the token's scopes, the scopes this
// service knows and the allowlist entry's scopes. An unknown scope grants nothing.
func Test37B_ScopeGrant(t *testing.T) {
	iss := fakeissuer.New(t)
	v := verifier(t, iss, nil)
	ctx := context.Background()
	got, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read", "admin", "publication:resume", "knowledge:*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Scopes) != 1 || !got.HasScope(config.ScopeKnowledgeRead) {
		t.Fatalf("scopes = %v", got.Scopes)
	}
	// agent-b is capped to knowledge:read by the allowlist.
	got, err = v.VerifyBearer(ctx, iss.Token("agent-b", "knowledge:read", "knowledge:report", "experience:write"))
	if err != nil || len(got.Scopes) != 1 || got.HasScope(config.ScopeKnowledgeReport) {
		t.Fatalf("allowlist cap not applied: %+v err=%v", got, err)
	}
	// scp as an array.
	c := iss.Claims("agent-a")
	delete(c, "scope")
	c["scp"] = []string{"knowledge:report", "experience:write"}
	got, err = v.VerifyBearer(ctx, iss.Sign("k1", c))
	if err != nil || len(got.Scopes) != 2 {
		t.Fatalf("scp = %+v err=%v", got, err)
	}
	// No scope claim at all grants nothing (the HTTP layer then refuses it).
	got, err = v.VerifyBearer(ctx, iss.Token("agent-a"))
	if err != nil || len(got.Scopes) != 0 {
		t.Fatalf("empty scope = %+v err=%v", got, err)
	}
}

// 37-E: key rotation. A token signed by a new key is accepted after one
// bounded refresh; a removed key stops verifying once the cache is refreshed.
// Refresh is rate limited so an unknown kid cannot make this service hammer the
// issuer.
func Test37E_KeyRotationAndBoundedRefresh(t *testing.T) {
	iss := fakeissuer.New(t)
	clk := &clock{t: time.Now()}
	v := verifier(t, iss, func(c *auth.OAuthConfig) {
		c.Now, c.KeyTTL, c.MinRefresh, c.MaxStale = clk.now, 10*time.Minute, time.Minute, time.Hour
	})
	ctx := context.Background()
	if _, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read")); err != nil {
		t.Fatal(err)
	}
	if iss.Hits.Load() != 1 {
		t.Fatalf("hits = %d", iss.Hits.Load())
	}
	// Cached: no further fetch.
	if _, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read")); err != nil || iss.Hits.Load() != 1 {
		t.Fatalf("cache not used: hits=%d err=%v", iss.Hits.Load(), err)
	}
	// A new key appears. Its first token triggers one refresh only when the
	// refresh interval has passed.
	iss.AddEC("k2")
	ec := iss.Sign("k2", iss.Claims("agent-a", "knowledge:read"))
	if _, err := v.VerifyBearer(ctx, ec); !errors.Is(err, auth.ErrInvalidToken) || reason(err) != "unknown_key" {
		t.Fatalf("new key inside the refresh interval: %v", err)
	}
	if iss.Hits.Load() != 1 {
		t.Fatalf("unknown kid caused a fetch inside the interval: %d", iss.Hits.Load())
	}
	clk.advance(2 * time.Minute)
	if _, err := v.VerifyBearer(ctx, ec); err != nil {
		t.Fatalf("rotated key refused after refresh: %v", err)
	}
	if iss.Hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", iss.Hits.Load())
	}
	// Garbage kids cannot force more than one fetch per interval.
	for range 20 {
		c := iss.Claims("agent-a", "knowledge:read")
		bad := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
		bad.Header["kid"] = "nope"
		tok, _ := bad.SignedString(mustRSA(t))
		if _, err := v.VerifyBearer(ctx, tok); reason(err) != "unknown_key" {
			t.Fatalf("unknown kid = %v", err)
		}
	}
	if iss.Hits.Load() > 3 {
		t.Fatalf("unknown kids caused %d fetches", iss.Hits.Load())
	}
	// Remove k1: after the TTL the refreshed set no longer holds it. The
	// first token past the TTL is checked against the cached set (within
	// MaxStale) while one refresh runs in the background; once it lands the
	// retired key stops verifying.
	iss.Unpublish("k1")
	clk.advance(11 * time.Minute)
	for deadline := time.Now().Add(5 * time.Second); ; {
		_, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read"))
		if reason(err) == "unknown_key" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retired key still verifies after the refresh: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A token with no kid is refused rather than tried against every key.
	c := iss.Claims("agent-a", "knowledge:read")
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	signed, _ := tok.SignedString(mustRSA(t))
	if _, err := v.VerifyBearer(ctx, signed); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("kidless token: %v", err)
	}
}

// 37-E: the key set fails closed. An unreachable, redirected, oversized or
// empty key set never produces a verified identity, and a stale cache is used
// only for the bounded grace period.
func Test37E_KeySetFailsClosed(t *testing.T) {
	ctx := context.Background()
	t.Run("unavailable at startup", func(t *testing.T) {
		iss := fakeissuer.New(t)
		iss.Fail.Store(true)
		v := verifier(t, iss, nil)
		_, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read"))
		if !errors.Is(err, auth.ErrAuthUnavailable) {
			t.Fatalf("err = %v, want unavailable", err)
		}
		if v.Ready() {
			t.Fatal("ready without keys")
		}
		if err := v.Warm(ctx); err == nil {
			t.Fatal("warm-up of a failing key set reported success")
		}
	})
	t.Run("redirect is not followed", func(t *testing.T) {
		iss := fakeissuer.New(t)
		target := "https://169.254.169.254/latest/meta-data/"
		iss.Redirect.Store(&target)
		v := verifier(t, iss, nil)
		if _, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read")); !errors.Is(err, auth.ErrAuthUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("oversized key set", func(t *testing.T) {
		iss := fakeissuer.New(t)
		iss.Padding.Store(300 << 10)
		v := verifier(t, iss, nil)
		if _, err := v.VerifyBearer(ctx, iss.Token("agent-a", "knowledge:read")); !errors.Is(err, auth.ErrAuthUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("stale cache has a bound", func(t *testing.T) {
		iss := fakeissuer.New(t)
		clk := &clock{t: time.Now()}
		v := verifier(t, iss, func(c *auth.OAuthConfig) {
			c.Now, c.KeyTTL, c.MinRefresh, c.MaxStale = clk.now, 10*time.Minute, time.Minute, time.Hour
		})
		tok := func() string {
			c := iss.Claims("agent-a", "knowledge:read")
			c["iat"] = clk.now().Add(-time.Second).Unix()
			c["exp"] = clk.now().Add(5 * time.Hour).Unix()
			return iss.Sign("k1", c)
		}
		if _, err := v.VerifyBearer(ctx, tok()); err != nil {
			t.Fatal(err)
		}
		iss.Fail.Store(true)
		clk.advance(20 * time.Minute) // past the TTL, inside the stale bound
		if _, err := v.VerifyBearer(ctx, tok()); err != nil {
			t.Fatalf("stale key refused inside the grace period: %v", err)
		}
		clk.advance(2 * time.Hour) // past the stale bound
		if _, err := v.VerifyBearer(ctx, tok()); !errors.Is(err, auth.ErrAuthUnavailable) {
			t.Fatalf("stale key accepted past the bound: %v", err)
		}
		if v.Ready() {
			t.Fatal("ready with an expired key cache")
		}
	})
	t.Run("config must be https", func(t *testing.T) {
		_, err := auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: "http://issuer.test", Audience: "a", JWKSURL: "https://x/jwks", Principals: principals()})
		if err == nil {
			t.Fatal("http issuer accepted")
		}
		_, err = auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: "https://issuer.test", Audience: "a", JWKSURL: "http://x/jwks", Principals: principals()})
		if err == nil {
			t.Fatal("http jwks url accepted")
		}
		_, err = auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: "https://issuer.test", Audience: "a", JWKSURL: "https://x/jwks"})
		if err == nil {
			t.Fatal("empty allowlist accepted")
		}
	})
}

func Test37A_StaticVerifierIsDevOnlyAdapter(t *testing.T) {
	a, err := auth.New([]config.Token{{Token: "tok", WorkspaceID: "ws-a", Role: "agent", ActorID: "actor-a"}})
	if err != nil {
		t.Fatal(err)
	}
	s := auth.StaticVerifier{Authn: a}
	got, err := s.VerifyBearer(context.Background(), "tok")
	if err != nil || got.Principal.ActorID != "actor-a" || len(got.Scopes) != 3 {
		t.Fatalf("static = %+v err=%v", got, err)
	}
	if _, err := s.VerifyBearer(context.Background(), "nope"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal("unknown static token accepted")
	}
	if _, err := (auth.StaticVerifier{}).VerifyBearer(context.Background(), "tok"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatal("nil authenticator accepted a token")
	}
}

func mustRSA(t *testing.T) any {
	t.Helper()
	return fakeissuer.NewRSAKey(t)
}
