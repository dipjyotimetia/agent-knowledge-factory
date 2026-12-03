package safehttp_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

func hostOf(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type fixedResolver map[string][]string

func (f fixedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	var out []net.IPAddr
	for _, ip := range f[host] {
		out = append(out, net.IPAddr{IP: net.ParseIP(ip)})
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

// 31-D: a zero budget prevents the first request, and a spent budget prevents
// the next one, including retries.
func Test31DBudgetIsReservedBeforeEveryRequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "0")
		if hits.Load() == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	policy := func(budget safehttp.Budget) safehttp.Policy {
		return safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true, Budget: budget, MaxRetries: 3, Sleep: func(context.Context, time.Duration) error { return nil }}
	}
	zero := safehttp.New(policy(&ingestion.CountBudget{Limit: 0}))
	if _, err := zero.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/x")}); !errors.Is(err, ingestion.ErrBudgetExhausted) {
		t.Fatalf("zero budget: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests were made with a zero budget", hits.Load())
	}
	// One unit: the first attempt is limited, and the retry would need a second.
	one := &ingestion.CountBudget{Limit: 1}
	if _, err := safehttp.New(policy(one)).Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/x")}); !errors.Is(err, ingestion.ErrBudgetExhausted) {
		t.Fatalf("one unit: %v", err)
	}
	if hits.Load() != 1 || one.Used() != 1 {
		t.Fatalf("hits=%d used=%d: the retry went out without a reservation", hits.Load(), one.Used())
	}
	// With room, the retry is itself reserved.
	two := &ingestion.CountBudget{Limit: 2}
	hits.Store(0)
	resp, err := safehttp.New(policy(two)).Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/x")})
	if err != nil || string(resp.Body) != "ok" || two.Used() != 2 {
		t.Fatalf("with room: %v used=%d", err, two.Used())
	}
}

func Test31DUnsafeURLsAreRefusedWithoutARequest(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	client := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv), "api.example.com"}, PathPrefixes: []string{"/repos/acme/"}})
	loop := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, PathPrefixes: []string{"/repos/acme/"}, AllowLoopback: true})
	for name, tc := range map[string]struct {
		c   *safehttp.Client
		raw string
	}{
		"plain http outside a fixture":    {client, srv.URL + "/repos/acme/x"},
		"credentials in the url":          {loop, "http://user:secret@" + hostOf(srv) + "/repos/acme/x"},
		"host not allowlisted":            {loop, "http://127.0.0.1:1/repos/acme/x"},
		"path outside the scope":          {loop, srv.URL + "/repos/other/x"},
		"path traversal":                  {loop, srv.URL + "/repos/acme/../other"},
		"encoded path traversal":          {loop, srv.URL + "/repos/acme/%2e%2e/other"},
		"https to the wrong port":         {client, "https://api.example.com:8443/repos/acme/x"},
		"unsupported scheme":              {client, "ftp://api.example.com/repos/acme/x"},
		"empty host":                      {client, "https:///repos/acme/x"},
		"metadata address is never valid": {loop, "http://169.254.169.254/repos/acme/x"},
	} {
		if _, err := tc.c.Do(context.Background(), safehttp.Request{URL: mustURL(t, tc.raw)}); !errors.Is(err, safehttp.ErrNotAllowed) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d refused requests reached the network", hits.Load())
	}
}

// SSRF: a name that resolves to a private, link-local or metadata address is
// refused, and one that resolves to a mix is refused too, so a rebinding
// answer cannot slip a private address in beside a public one.
func Test31DResolvedAddressesAreVetted(t *testing.T) {
	resolver := fixedResolver{
		"private.example":  {"10.1.2.3"},
		"metadata.example": {"169.254.169.254"},
		"mixed.example":    {"93.184.216.34", "192.168.0.7"},
		"v6.example":       {"fd00:ec2::254"},
		"mapped.example":   {"::ffff:10.0.0.1"},
		"loopback.example": {"127.0.0.1"},
	}
	for host := range resolver {
		client := safehttp.New(safehttp.Policy{Hosts: []string{host}, Resolver: resolver, Timeout: 2 * time.Second})
		_, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, "https://"+host+"/x")})
		if !errors.Is(err, safehttp.ErrNotAllowed) {
			t.Errorf("%s: err = %v, want the address refused", host, err)
		}
	}
	for ip, want := range map[string]bool{
		"8.8.8.8": false, "93.184.216.34": false, "10.0.0.1": true, "172.16.0.1": true, "192.168.1.1": true, "169.254.169.254": true,
		"100.64.0.1": true, "127.0.0.1": true, "0.0.0.0": true, "224.0.0.1": true, "::1": true, "fe80::1": true, "fc00::1": true, "2001:4860:4860::8888": false,
		"::ffff:127.0.0.1": true,
		"0.1.2.3":          true, "2002:7f00:1::1": true, "2001:0:4136:e378:8000:63bf:3fff:fdd2": true, "64:ff9b:1::1": true, "fec0::1": true,
	} {
		if got := safehttp.Blocked(netip.MustParseAddr(ip), false); got != want {
			t.Errorf("Blocked(%s) = %t, want %t", ip, got, want)
		}
	}
	// A fixture may reach loopback, never link-local.
	if safehttp.Blocked(netip.MustParseAddr("127.0.0.1"), true) || !safehttp.Blocked(netip.MustParseAddr("169.254.169.254"), true) {
		t.Fatal("the loopback fixture exception is wrong")
	}
}

// A redirect to another origin is refused before it is followed, and the token
// is not sent to it.
func Test31DRedirectsNeverLeaveTheOrigin(t *testing.T) {
	var evilHits atomic.Int32
	var seen atomic.Value
	evil := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		seen.Store(r.Header.Get("Authorization"))
	}))
	defer evil.Close()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/other-origin":
			http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
		case "/same-origin":
			http.Redirect(w, r, srv.URL+"/final", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, srv.URL+"/loop", http.StatusFound)
		case "/final":
			_, _ = w.Write([]byte("final:" + r.Header.Get("Authorization")))
		}
	}))
	defer srv.Close()
	client := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv), hostOf(evil)}, AllowLoopback: true, MaxRedirects: 2})
	if _, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/other-origin"), Bearer: "tok"}); !errors.Is(err, safehttp.ErrNotAllowed) {
		t.Fatalf("cross-origin redirect: %v", err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("the other origin received %d requests", evilHits.Load())
	}
	resp, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/same-origin"), Bearer: "tok"})
	if err != nil || string(resp.Body) != "final:Bearer tok" {
		t.Fatalf("same-origin redirect: %v %v", resp, err)
	}
	if _, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/loop")}); !errors.Is(err, safehttp.ErrNotAllowed) {
		t.Fatalf("redirect loop: %v", err)
	}
	noFollow := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true})
	if _, err := noFollow.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+"/same-origin")}); !errors.Is(err, safehttp.ErrNotAllowed) {
		t.Fatalf("a client with no redirects followed one: %v", err)
	}
}

func Test31DOversizedResponsesAreRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/declared" {
			w.Header().Set("Content-Length", "100000")
		}
		_, _ = w.Write([]byte(strings.Repeat("a", 100000)))
	}))
	defer srv.Close()
	client := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true, MaxBytes: 1000})
	for _, path := range []string{"/declared", "/chunked"} {
		if _, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, srv.URL+path)}); !errors.Is(err, safehttp.ErrTooLarge) {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

// Errors carry no token and no query string, and a refused credential is not
// retried as if it were a transient failure.
func Test31DErrorsAreSafeAndInvalidCredentialsAreNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	url := srv.URL + "/x?token=query-secret"
	client := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true, MaxRetries: 3})
	resp, err := client.Do(context.Background(), safehttp.Request{URL: mustURL(t, url), Bearer: "bearer-secret"})
	if err != nil || resp.Status != http.StatusUnauthorized || hits.Load() != 1 {
		t.Fatalf("401: %+v %v hits=%d", resp, err, hits.Load())
	}
	srv.Close()
	_, err = client.Do(context.Background(), safehttp.Request{URL: mustURL(t, url), Bearer: "bearer-secret"})
	if err == nil {
		t.Fatal("a closed server succeeded")
	}
	for _, secret := range []string{"query-secret", "bearer-secret", "127.0.0.1"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}
