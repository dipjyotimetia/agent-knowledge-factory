package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// JWKS limits. The key set URL is operator configuration, so the fetch host is
// fixed. The response is bounded and a redirect is never followed.
const (
	jwksMaxBytes     = 256 << 10
	jwksMaxKeys      = 64
	jwksFetchTimeout = 5 * time.Second
	rsaMinBits       = 2048
)

var errUnknownKey = errors.New("unknown signing key")

// jwk is the wire form of one key. Only the members this service uses are read.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type cachedKey struct {
	key crypto.PublicKey
	alg string
}

// keySet caches the issuer's signing keys. It fetches at most once per
// minRefresh, uses a cached key after a failed refresh for at most maxStale,
// and fails closed on a key it does not hold.
type keySet struct {
	url        string
	client     *http.Client
	now        func() time.Time
	ttl        time.Duration
	minRefresh time.Duration
	maxStale   time.Duration

	// flightMu guards flight, the done channel of the one fetch in flight;
	// later callers join it instead of starting another. mu guards the cache
	// and is never held across the HTTP call, so a token whose key is cached
	// never waits for a fetch.
	flightMu    sync.Mutex
	flight      chan struct{}
	mu          sync.RWMutex
	keys        map[string]cachedKey
	fetchedAt   time.Time
	lastAttempt time.Time
	lastFailed  bool
}

func newKeySet(rawURL string, client *http.Client, now func() time.Time, ttl, minRefresh, maxStale time.Duration) *keySet {
	return &keySet{url: rawURL, client: client, now: now, ttl: ttl, minRefresh: minRefresh, maxStale: maxStale}
}

// ready reports whether keys are loaded and not older than the staleness bound.
func (k *keySet) ready() bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return len(k.keys) > 0 && k.now().Sub(k.fetchedAt) < k.maxStale
}

// lookup returns the key for kid. alg is the algorithm named by the key, empty
// when the key does not name one.
func (k *keySet) lookup(ctx context.Context, kid string) (crypto.PublicKey, string, error) {
	if kid == "" {
		return nil, "", errUnknownKey
	}
	now := k.now()
	k.mu.RLock()
	fetchedAt := k.fetchedAt
	fresh := !fetchedAt.IsZero() && now.Sub(fetchedAt) < k.ttl
	key, ok := k.keys[kid]
	k.mu.RUnlock()
	if ok && fresh {
		return key.key, key.alg, nil
	}
	if ok && now.Sub(fetchedAt) < k.maxStale {
		// A known key past its TTL but within maxStale is served at once; the
		// refresh runs in the background and this request does not wait on it.
		k.startRefresh(ctx)
		return key.key, key.alg, nil
	}
	// An unknown kid, or a key past maxStale, needs the fetch result. The
	// wait honours ctx; the fetch itself is detached and still recorded.
	if done := k.startRefresh(ctx); done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, "", fmt.Errorf("%w: %w", errJWKSUnavailable, ctx.Err())
		}
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	if key, ok := k.keys[kid]; ok && now.Sub(k.fetchedAt) < k.maxStale {
		return key.key, key.alg, nil
	}
	if k.lastFailed || len(k.keys) == 0 {
		return nil, "", errJWKSUnavailable
	}
	return nil, "", errUnknownKey
}

var errJWKSUnavailable = errors.New("key set unavailable")

// startRefresh starts a fetch unless one is in flight or one was attempted
// within minRefresh. It returns a channel closed when the fetch in flight
// finishes, or nil when throttled. The fetch is detached from the caller (it
// keeps its own timeout), so a cancelled request cannot abort it unrecorded
// and defeat the throttle.
func (k *keySet) startRefresh(ctx context.Context) <-chan struct{} {
	k.flightMu.Lock()
	defer k.flightMu.Unlock()
	if k.flight != nil {
		return k.flight
	}
	now := k.now()
	k.mu.RLock()
	throttled := !k.lastAttempt.IsZero() && now.Sub(k.lastAttempt) < k.minRefresh
	k.mu.RUnlock()
	if throttled {
		return nil
	}
	done := make(chan struct{})
	k.flight = done
	detached := context.WithoutCancel(ctx)
	go func() {
		keys, err := k.fetch(detached)
		k.mu.Lock()
		if err != nil {
			k.lastAttempt, k.lastFailed = now, true
		} else {
			k.keys, k.fetchedAt, k.lastAttempt, k.lastFailed = keys, now, now, false
		}
		k.mu.Unlock()
		k.flightMu.Lock()
		k.flight = nil
		k.flightMu.Unlock()
		close(done)
	}()
	return done
}

func (k *keySet) fetch(ctx context.Context) (map[string]cachedKey, error) {
	ctx, cancel := context.WithTimeout(ctx, jwksFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil) // #nosec G704 -- the URL is operator configuration (MCP or /v1 OIDC jwks_url), not request input
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := k.client.Do(req) // #nosec G107 G704 -- the URL is operator configuration, not request input
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("key set answered %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxBytes+1))
	if err != nil || len(raw) > jwksMaxBytes {
		return nil, errors.New("key set unreadable or too large")
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil || len(set.Keys) == 0 || len(set.Keys) > jwksMaxKeys {
		return nil, errors.New("key set invalid")
	}
	out := map[string]cachedKey{}
	for _, entry := range set.Keys {
		key, err := entry.public()
		if err != nil || entry.Kid == "" {
			continue // a key we cannot use is skipped, never guessed
		}
		if _, dup := out[entry.Kid]; dup {
			delete(out, entry.Kid) // an ambiguous kid is unusable
			continue
		}
		out[entry.Kid] = cachedKey{key: key, alg: entry.Alg}
	}
	if len(out) == 0 {
		return nil, errors.New("key set holds no usable key")
	}
	return out, nil
}

func (j jwk) public() (crypto.PublicKey, error) {
	if j.Use != "" && j.Use != "sig" {
		return nil, errors.New("not a signing key")
	}
	switch j.Kty {
	case "RSA":
		n, err := b64Int(j.N)
		if err != nil {
			return nil, err
		}
		e, err := b64Int(j.E)
		if err != nil || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 {
			return nil, errors.New("bad exponent")
		}
		if n.BitLen() < rsaMinBits {
			return nil, errors.New("rsa key too small")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch j.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		default:
			return nil, errors.New("unsupported curve")
		}
		size := (curve.Params().BitSize + 7) / 8
		x, err := fixedBytes(j.X, size)
		if err != nil {
			return nil, err
		}
		y, err := fixedBytes(j.Y, size)
		if err != nil {
			return nil, err
		}
		// ParseUncompressedPublicKey rejects a point that is not on the curve.
		pub, err := ecdsa.ParseUncompressedPublicKey(curve, append(append([]byte{4}, x...), y...))
		if err != nil {
			return nil, errors.New("invalid curve point")
		}
		return pub, nil
	case "OKP":
		if j.Crv != "Ed25519" {
			return nil, errors.New("unsupported curve")
		}
		raw, err := base64.RawURLEncoding.DecodeString(j.X)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, errors.New("bad key")
		}
		return ed25519.PublicKey(raw), nil
	}
	return nil, errors.New("unsupported key type")
}

func fixedBytes(s string, size int) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) != size {
		return nil, errors.New("bad coordinate")
	}
	return raw, nil
}

func b64Int(s string) (*big.Int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		return nil, errors.New("bad integer")
	}
	return new(big.Int).SetBytes(raw), nil
}

// noRedirectClient returns an HTTP client that never follows a redirect.
func noRedirectClient() *http.Client {
	return &http.Client{
		Timeout:       jwksFetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func requireHTTPS(raw string, insecureLoopback bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("invalid url")
	}
	if u.Scheme == "https" || (insecureLoopback && u.Scheme == "http") {
		return nil
	}
	return errors.New("url must be https")
}
