package safehttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

func TestRetryAfterIsBoundedAndNeverNegative(t *testing.T) {
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"", time.Second},
		{"3", 3 * time.Second},
		{"-5", 0},
		{"99999999999999", 24 * time.Hour},
		{"999999999999999999999999", time.Second}, // not an int64: malformed
		{"soon", time.Second},
		{time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat), 0},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.header != "" {
			h.Set("Retry-After", tc.header)
		}
		if got := safehttp.RetryAfter(h); got != tc.want {
			t.Errorf("RetryAfter(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
	far := http.Header{"Retry-After": {time.Now().Add(1000 * time.Hour).UTC().Format(http.TimeFormat)}}
	if got := safehttp.RetryAfter(far); got != 24*time.Hour {
		t.Errorf("far date = %v, want the one-day bound", got)
	}
}

// Post sends the caller's headers and bearer like Do, never a cookie or an
// overriding Authorization header, and retries a 503 within the budget.
func TestPostSendsHeadersAndRetries(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Test") != "1" ||
			r.Header.Get("Cookie") != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request headers: %v", r.Header)
		}
		if calls == 1 {
			w.Header().Set("Retry-After", "99999999999999")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`ok`))
	}))
	defer srv.Close()
	var waits []time.Duration
	c := safehttp.New(safehttp.Policy{Hosts: []string{hostOf(srv)}, AllowLoopback: true, MaxRetries: 1, MaxBackoff: time.Second,
		Sleep: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }})
	u, _ := url.Parse(srv.URL + "/token")
	resp, err := c.Post(t.Context(), safehttp.Request{URL: u, Bearer: "tok", Header: http.Header{"X-Test": {"1"}, "Cookie": {"c=1"}, "Authorization": {"Basic x"}}},
		[]byte(`{}`), "application/json")
	if err != nil || resp.Status != http.StatusOK || calls != 2 {
		t.Fatalf("post: %+v %v calls=%d", resp, err, calls)
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("waits = %v, want one capped wait of 1s (an overflowing Retry-After must not become zero)", waits)
	}
}
