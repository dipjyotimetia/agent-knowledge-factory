package publish

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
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

// Every GitHub read and the GraphQL call report a spent quota as a rate
// limit, not as a bare status that reads as a permission refusal.
func TestEveryCallSiteMarksRateLimits(t *testing.T) {
	client, _, _ := flakyServer(t, 1000, func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	})
	ctx := context.Background()
	sha := strings.Repeat("a", 40)
	for name, call := range map[string]func() error{
		"tree":       func() error { _, _, err := client.treeEntries(ctx, "main", ""); return err },
		"pull":       func() error { _, err := client.pullNode(ctx, 1); return err },
		"pull files": func() error { _, _, err := client.pullFiles(ctx, 1, sha, AutoMergePolicy{}); return err },
		"content":    func() error { _, err := client.blobAt(ctx, "a.md", sha); return err },
		"check runs": func() error { _, _, err := client.checkRuns(ctx, sha); return err },
		"graphql": func() error {
			return client.graph(ctx, disableAutoMergeQuery, map[string]string{"pullRequestId": "PR_kwDOA"})
		},
	} {
		var status *HTTPError
		if err := call(); !errors.As(err, &status) || !status.RateLimited {
			t.Errorf("%s: %v", name, err)
		}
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
