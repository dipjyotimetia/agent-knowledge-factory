package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/jackc/pgx/v5"
)

// The unauthenticated webhook routes are throttled per peer address before
// any work: a looping caller gets 429 with Retry-After, another peer is
// unaffected.
func TestWebhookRoutesAreThrottledPerPeer(t *testing.T) {
	srv := api.New(nil, nil, nil, nil)
	handler := srv.Handler()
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

type countingDB struct{ calls atomic.Int32 }

func (c *countingDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	c.calls.Add(1)
	return nil
}

// A source webhook whose signature cannot be an HMAC-SHA256 value is refused
// before any database transaction.
func TestSourceWebhookRefusesMalformedSignatureWithoutTheDatabase(t *testing.T) {
	db := &countingDB{}
	srv := api.New(nil, nil, nil, nil)
	srv.SourceEvents = &sources.WebhookIngest{DB: db}
	handler := srv.Handler()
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
	srv := api.New(nil, nil, nil, nil)
	srv.WebhookSecret = "secret"
	handler := srv.Handler()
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
	srv := api.New(nil, nil, nil, nil)
	srv.WebhookSecret = "secret"
	handler := srv.Handler()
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
	srv := api.New(nil, nil, nil, nil)
	handler := srv.Handler()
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
