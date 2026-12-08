// Package fakeissuer is an in-process OAuth authorization server stand-in for
// tests: it serves a JWKS and signs access tokens. It contacts nothing outside
// the test process, so default tests need no network and no real identity
// provider.
package fakeissuer

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Issuer serves a key set and mints tokens.
type Issuer struct {
	// Name is the iss claim of minted tokens and the issuer a verifier is
	// configured with.
	Name string
	// Audience is the aud claim of minted tokens.
	Audience string

	t      testing.TB
	server *httptest.Server
	mu     sync.Mutex
	keys   map[string]crypto.Signer
	order  []string // published kids; an unpublished key can still sign
	// Hits counts key set fetches.
	Hits atomic.Int64
	// Fail makes the key set endpoint answer 500.
	Fail atomic.Bool
	// Redirect makes the key set endpoint answer a redirect to Target.
	Redirect atomic.Pointer[string]
	// Padding is appended to the key set response to test size limits.
	Padding atomic.Int64
}

// New starts the issuer. It holds one RSA key with kid "k1".
func New(t testing.TB) *Issuer {
	t.Helper()
	i := &Issuer{Name: "https://issuer.test", Audience: "https://akf.test/mcp", t: t, keys: map[string]crypto.Signer{}}
	i.AddRSA("k1")
	i.server = httptest.NewServer(http.HandlerFunc(i.serve))
	t.Cleanup(i.server.Close)
	return i
}

// JWKSURL is where the key set is served.
func (i *Issuer) JWKSURL() string { return i.server.URL + "/jwks" }

// Client is an HTTP client for the key set server.
func (i *Issuer) Client() *http.Client { return i.server.Client() }

// AddRSA adds a 2048-bit RSA signing key.
func (i *Issuer) AddRSA(kid string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		i.t.Fatal(err)
	}
	i.add(kid, key)
}

// AddEC adds a P-256 key.
func (i *Issuer) AddEC(kid string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		i.t.Fatal(err)
	}
	i.add(kid, key)
}

// AddEd25519 adds an Ed25519 key.
func (i *Issuer) AddEd25519(kid string) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		i.t.Fatal(err)
	}
	i.add(kid, key)
}

func (i *Issuer) add(kid string, key crypto.Signer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, ok := i.keys[kid]; !ok {
		i.order = append(i.order, kid)
	}
	i.keys[kid] = key
}

// Unpublish drops a key from the served set (key rotation). The issuer can
// still sign with it, which models a retired key that is still in circulation.
func (i *Issuer) Unpublish(kid string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if n := slices.Index(i.order, kid); n >= 0 {
		i.order = slices.Delete(i.order, n, n+1)
	}
}

func (i *Issuer) serve(w http.ResponseWriter, _ *http.Request) {
	i.Hits.Add(1)
	if target := i.Redirect.Load(); target != nil {
		w.Header().Set("Location", *target)
		w.WriteHeader(http.StatusFound)
		return
	}
	if i.Fail.Load() {
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	i.mu.Lock()
	var keys []map[string]string
	for _, kid := range i.order {
		keys = append(keys, publicJWK(kid, i.keys[kid]))
	}
	i.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{"keys": keys}) // cannot fail: maps of strings
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
	if pad := i.Padding.Load(); pad > 0 {
		_, _ = w.Write(make([]byte, pad))
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func publicJWK(kid string, key crypto.Signer) map[string]string {
	switch k := key.(type) {
	case *rsa.PrivateKey:
		return map[string]string{"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
			"n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
	case *ecdsa.PrivateKey:
		// Bytes is the uncompressed point 0x04 || X || Y, 32 bytes each on P-256.
		point, err := k.PublicKey.Bytes()
		if err != nil || len(point) != 65 {
			return nil
		}
		return map[string]string{"kty": "EC", "kid": kid, "use": "sig", "alg": "ES256", "crv": "P-256",
			"x": b64(point[1:33]), "y": b64(point[33:])}
	case ed25519.PrivateKey:
		return map[string]string{"kty": "OKP", "kid": kid, "use": "sig", "alg": "EdDSA", "crv": "Ed25519",
			"x": b64(k.Public().(ed25519.PublicKey))}
	}
	return nil
}

// Claims returns valid claims for a subject: this issuer, this audience, five
// minutes of life and the given scopes.
func (i *Issuer) Claims(subject string, scopes ...string) jwt.MapClaims {
	now := time.Now()
	scope := strings.Join(scopes, " ")
	return jwt.MapClaims{
		"iss": i.Name, "aud": i.Audience, "sub": subject, "scope": scope,
		"iat": now.Add(-time.Second).Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
}

// Sign signs claims with the key kid. The algorithm follows the key type.
func (i *Issuer) Sign(kid string, claims jwt.MapClaims) string {
	i.t.Helper()
	i.mu.Lock()
	key := i.keys[kid]
	i.mu.Unlock()
	if key == nil {
		i.t.Fatalf("fakeissuer: no key %q", kid)
	}
	var method jwt.SigningMethod
	switch key.(type) {
	case *rsa.PrivateKey:
		method = jwt.SigningMethodRS256
	case *ecdsa.PrivateKey:
		method = jwt.SigningMethodES256
	default:
		method = jwt.SigningMethodEdDSA
	}
	tok := jwt.NewWithClaims(method, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		i.t.Fatal(err)
	}
	return signed
}

// Token mints a valid token for subject under key k1.
func (i *Issuer) Token(subject string, scopes ...string) string {
	i.t.Helper()
	return i.Sign("k1", i.Claims(subject, scopes...))
}

// Foreign returns a signed token from a key this issuer never published.
func (i *Issuer) Foreign(claims jwt.MapClaims) string {
	i.t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		i.t.Fatal(err)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = "k1" // claims the published kid with another key
	signed, err := tok.SignedString(key)
	if err != nil {
		i.t.Fatal(err)
	}
	return signed
}

// NewRSAKey returns a throwaway RSA key that no issuer publishes.
func NewRSAKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
