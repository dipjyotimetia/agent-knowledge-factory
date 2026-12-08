package publish

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// A rate-limit 403 is marked so the durable operation retries it later. A
// permission 403 is not.
func TestStatusErrorTellsRateLimitsFromRefusals(t *testing.T) {
	g := &GitHub{now: func() time.Time { return time.Unix(1_700_000_000, 0) }}
	header := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	for _, tc := range []struct {
		name    string
		status  int
		header  http.Header
		body    string
		limited bool
		wait    time.Duration
	}{
		{"primary quota spent", 403, header("X-RateLimit-Remaining", "0", "X-RateLimit-Reset", strconv.Itoa(1_700_000_000+120)), `{"message":"API rate limit exceeded"}`, true, 121 * time.Second},
		{"retry-after", 403, header("Retry-After", "30"), `{}`, true, 30 * time.Second},
		{"secondary limit message", 403, nil, `{"message":"You have exceeded a secondary rate limit."}`, true, secondaryLimitWait},
		{"too many requests", 429, nil, ``, true, 0},
		{"permission refused", 403, header("X-RateLimit-Remaining", "4999"), `{"message":"Resource not accessible by integration"}`, false, 0},
		{"not found", 404, header("Retry-After", "30"), ``, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := g.statusError(http.MethodPost, tc.status, tc.header, []byte(tc.body))
			if got.Status != tc.status || got.RateLimited != tc.limited || got.RetryAfter != tc.wait {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// A wait longer than the in-process retry budget surfaces as a marked error.
func TestLongRateLimitWaitSurfacesAsRateLimited(t *testing.T) {
	client, _, _ := flakyServer(t, 100, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := client.DefaultHead(context.Background())
	var status *HTTPError
	if !errors.As(err, &status) || !status.RateLimited || status.RetryAfter != time.Hour {
		t.Fatalf("err = %v", err)
	}
}
