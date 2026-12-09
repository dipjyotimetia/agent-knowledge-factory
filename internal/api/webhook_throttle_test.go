package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
