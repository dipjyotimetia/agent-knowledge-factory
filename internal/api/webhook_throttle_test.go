package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/jackc/pgx/v5"
)

// The unauthenticated webhook routes are throttled per peer address before
// any work: a looping caller gets 429 with Retry-After, another peer is
// unaffected.
func TestWebhookRoutesAreThrottledPerPeer(t *testing.T) {
	srv := api.New(api.Deps{})
	handler := apicontract.Wrap(t, srv.Handler())
	for _, path := range []string{"/v1/github/webhook", "/v1/sources/src/events"} {
		var limited *httptest.ResponseRecorder
		for range 400 {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.RemoteAddr = "203.0.113.7:4000"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				limited = rec
				break
			}
		}
		if limited == nil || limited.Header().Get("Retry-After") == "" || !strings.Contains(limited.Body.String(), "rate_limited") {
			t.Fatalf("%s: a looping peer was never throttled", path)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		req.RemoteAddr = "198.51.100.9:4000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("%s: another peer was throttled", path)
		}
	}
}

// Behind a trusted proxy the throttle keys senders by the forwarded client
// address, so one client looping through the proxy does not get every other
// sender refused. A forwarded header from an untrusted peer is ignored, a
// client cannot escape its bucket by prepending addresses, and IPv6 senders
// share a /64 bucket.
func TestWebhookThrottleBehindTrustedProxy(t *testing.T) {
	srv := api.New(api.Deps{
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	})
	handler := apicontract.Wrap(t, srv.Handler())
	send := func(remote string, forwarded ...string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook", strings.NewReader("{}"))
		req.RemoteAddr = remote
		for _, f := range forwarded {
			req.Header.Add("X-Forwarded-For", f)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	exhaust := func(remote string, forwarded func(i int) string) {
		t.Helper()
		for i := range 400 {
			if send(remote, forwarded(i)) == http.StatusTooManyRequests {
				return
			}
		}
		t.Fatal("the looping sender was never throttled")
	}
	// A spoofed left-most entry varies each time; the proxy-appended one does not.
	exhaust("10.0.0.5:4000", func(i int) string { return fmt.Sprintf("192.0.2.%d, 203.0.113.7", i%250) })
	if code := send("10.0.0.6:4000", "198.51.100.9"); code == http.StatusTooManyRequests {
		t.Fatal("another client behind the proxy was throttled")
	}
	if code := send("10.0.0.5:4000", "203.0.113.7, 10.0.0.9"); code != http.StatusTooManyRequests {
		t.Fatalf("a chained trusted hop hid the looping client: %d", code)
	}
	// An untrusted peer's forwarded header is not believed.
	exhaust("198.51.100.20:4000", func(i int) string { return fmt.Sprintf("192.0.2.%d", i%250) })
	// IPv6 senders in one /64 share a bucket; another /64 does not.
	exhaust("[2001:db8:1:2::1]:4000", func(int) string { return "" })
	if code := send("[2001:db8:1:2::ffff]:4000"); code != http.StatusTooManyRequests {
		t.Fatalf("another address in the same /64 escaped: %d", code)
	}
	if code := send("[2001:db8:1:3::1]:4000"); code == http.StatusTooManyRequests {
		t.Fatal("another /64 was throttled")
	}
}

type countingDB struct{ calls atomic.Int32 }

func (c *countingDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	c.calls.Add(1)
	return nil
}

// A source webhook whose signature cannot be an HMAC-SHA256 value is refused
// before any database transaction.
func TestSourceWebhookRefusesMalformedSignatureWithoutTheDatabase(t *testing.T) {
	db := &countingDB{}
	srv := api.New(api.Deps{
		SourceEvents: &sources.WebhookIngest{DB: db},
	})
	handler := apicontract.Wrap(t, srv.Handler())
	now := strconv.FormatInt(time.Now().Unix(), 10)
	for _, sig := range []string{"", "sha256=zz", "sha1=" + strings.Repeat("a", 64), "sha256=" + strings.Repeat("A", 64)} {
		req := httptest.NewRequest(http.MethodPost, "/v1/sources/src/events", strings.NewReader(`{"kind":"upsert"}`))
		req.Header.Set("X-AKF-Workspace", "banking-demo")
		req.Header.Set("X-AKF-Timestamp", now)
		req.Header.Set("X-AKF-Signature-256", sig)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("signature %q: %d %s", sig, rec.Code, rec.Body)
		}
	}
	if n := db.calls.Load(); n != 0 {
		t.Fatalf("malformed signatures opened %d transactions", n)
	}
}

// An oversized webhook body answers 413 payload_too_large on both routes.
func TestWebhookOversizedBodyIs413(t *testing.T) {
	srv := api.New(api.Deps{
		WebhookSecret: "secret",
	})
	handler := apicontract.Wrap(t, srv.Handler())
	for path, size := range map[string]int{"/v1/github/webhook": 1<<20 + 1, "/v1/sources/src/events": 64<<10 + 1} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(strings.Repeat("a", size)))
		req.RemoteAddr = "203.0.113.20:4000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "payload_too_large") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

// Slow unauthenticated GitHub senders do not hold the route-wide in-flight
// slots: a delivery is refused on its signature while more than
// webhookInFlight bodies are still being read.
func TestGitHubWebhookSlowSendersDoNotStarveRoute(t *testing.T) {
	srv := api.New(api.Deps{
		WebhookSecret: "secret",
	})
	handler := apicontract.Wrap(t, srv.Handler())
	var wg sync.WaitGroup
	writers := make([]*io.PipeWriter, 0, 12)
	for i := range 12 {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook", pr)
		req.RemoteAddr = fmt.Sprintf("203.0.113.%d:4000", 30+i)
		wg.Go(func() { handler.ServeHTTP(httptest.NewRecorder(), req) })
	}
	t.Cleanup(func() {
		for _, pw := range writers {
			_ = pw.Close()
		}
		wg.Wait()
	})
	time.Sleep(50 * time.Millisecond) // let every slow request start reading
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook", strings.NewReader("{}"))
	req.RemoteAddr = "198.51.100.40:4000"
	req.Header.Set("X-Hub-Signature-256", "sha256=00")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("delivery behind slow senders: %d %s", rec.Code, rec.Body)
	}
}

// The source route caps one peer's requests in flight before the body read.
func TestSourceWebhookPerPeerInFlight(t *testing.T) {
	srv := api.New(api.Deps{})
	handler := apicontract.Wrap(t, srv.Handler())
	var wg sync.WaitGroup
	writers := make([]*io.PipeWriter, 0, 4)
	for range 4 {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		req := httptest.NewRequest(http.MethodPost, "/v1/sources/src/events", pr)
		req.RemoteAddr = "203.0.113.50:4000"
		wg.Go(func() { handler.ServeHTTP(httptest.NewRecorder(), req) })
	}
	t.Cleanup(func() {
		for _, pw := range writers {
			_ = pw.Close()
		}
		wg.Wait()
	})
	time.Sleep(50 * time.Millisecond)
	req := httptest.NewRequest(http.MethodPost, "/v1/sources/src/events", strings.NewReader("{}"))
	req.RemoteAddr = "203.0.113.50:4001"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "too_many_requests") {
		t.Fatalf("fifth request from one peer: %d %s", rec.Code, rec.Body)
	}
	other := httptest.NewRequest(http.MethodPost, "/v1/sources/src/events", strings.NewReader("{}"))
	other.RemoteAddr = "198.51.100.50:4000"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, other)
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("another peer was refused: %s", rec.Body)
	}
}
