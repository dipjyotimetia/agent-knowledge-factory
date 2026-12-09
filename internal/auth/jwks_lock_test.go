package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A fetch triggered by an unknown kid must not block verification of tokens
// whose key is cached and fresh.
func TestKeySetFetchDoesNotBlockCachedKeys(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(b []byte) string {
		out := make([]byte, 32)
		copy(out[32-len(b):], b)
		return base64.RawURLEncoding.EncodeToString(out)
	}
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "kid": "k1", "alg": "ES256", "use": "sig",
		"x": pad(priv.X.Bytes()), "y": pad(priv.Y.Bytes()),
	}}})
	var calls atomic.Int32
	release := make(chan struct{})
	inFlight := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			close(inFlight)
			<-release // the second fetch hangs until the test lets it go
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	set := newKeySet(srv.URL, srv.Client(), time.Now, time.Hour, 0, 2*time.Hour)
	if _, _, err := set.lookup(context.Background(), "k1"); err != nil {
		t.Fatal(err)
	}
	unknown := make(chan error, 1)
	go func() {
		_, _, err := set.lookup(context.Background(), "k2")
		unknown <- err
	}()
	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		t.Fatal("the unknown kid never triggered a fetch")
	}
	cached := make(chan error, 1)
	go func() {
		_, _, err := set.lookup(context.Background(), "k1")
		cached <- err
	}()
	select {
	case err := <-cached:
		if err != nil {
			t.Fatalf("cached key lookup: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cached, fresh key waited for another token's JWKS fetch")
	}
	close(release)
	if err := <-unknown; !errors.Is(err, errUnknownKey) {
		t.Fatalf("unknown kid: %v", err)
	}
}

// A request whose context is already cancelled must still record its attempt,
// so cancelled requests cannot be used to defeat the refresh throttle.
func TestKeySetCancelledRequestStillThrottles(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	set := newKeySet(srv.URL, srv.Client(), time.Now, time.Hour, time.Hour, 2*time.Hour)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 3 {
		if _, _, err := set.lookup(cancelled, "k1"); !errors.Is(err, errJWKSUnavailable) {
			t.Fatalf("lookup: %v", err)
		}
	}
	// The fetch is detached from the cancelled caller, so it may land after
	// lookup returned; it must still land, and only once.
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for range 3 {
		_, _, _ = set.lookup(cancelled, "k1")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("key set fetched %d times within the refresh interval, want 1", n)
	}
}

// testJWKS returns a one-key JWKS body for kid.
func testJWKS(t *testing.T, kid string) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pad := func(b []byte) string {
		out := make([]byte, 32)
		copy(out[32-len(b):], b)
		return base64.RawURLEncoding.EncodeToString(out)
	}
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "kid": kid, "alg": "ES256", "use": "sig",
		"x": pad(priv.X.Bytes()), "y": pad(priv.Y.Bytes()),
	}}})
	return body
}

// A cached key past its TTL but within maxStale is served at once while one
// background refresh runs; the request does not wait on the fetch.
func TestKeySetStaleKeyServedWhileRefreshing(t *testing.T) {
	body := testJWKS(t, "k1")
	var calls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			<-release
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	var clock atomic.Int64
	base := time.Now()
	now := func() time.Time { return base.Add(time.Duration(clock.Load())) }
	set := newKeySet(srv.URL, srv.Client(), now, time.Minute, 0, time.Hour)
	if _, _, err := set.lookup(context.Background(), "k1"); err != nil {
		t.Fatal(err)
	}
	clock.Store(int64(2 * time.Minute)) // past TTL, within maxStale
	for range 3 {
		done := make(chan error, 1)
		go func() {
			_, _, err := set.lookup(context.Background(), "k1")
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("stale lookup: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a stale but usable key waited for the refresh")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("fetches = %d, want 2 (one initial, one single-flight background refresh)", n)
	}
}

// A caller waiting on a fetch for an unknown kid returns when its context
// ends, without waiting for the fetch.
func TestKeySetWaitHonoursContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	set := newKeySet(srv.URL, srv.Client(), time.Now, time.Hour, 0, 2*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := set.lookup(ctx, "k1")
	if !errors.Is(err, errJWKSUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lookup: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("lookup ignored its context while waiting for the fetch")
	}
}
