package publish

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

type recordedSleeps struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (r *recordedSleeps) sleep(_ context.Context, d time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delays = append(r.delays, d)
	return nil
}

func (r *recordedSleeps) all() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.delays...)
}

// flakyServer answers the first failures requests with respond, then 200.
func flakyServer(t *testing.T, failures int32, respond func(http.ResponseWriter)) (*GitHub, *atomic.Int32, *recordedSleeps) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= failures {
			respond(w)
			return
		}
		_, _ = w.Write([]byte(`{"object":{"sha":"` + strings.Repeat("a", 40) + `"}}`))
	}))
	t.Cleanup(server.Close)
	sleeps := &recordedSleeps{}
	client := &GitHub{BaseURL: server.URL, Owner: "fixture", Repo: "knowledge", HTTP: server.Client(), sleep: sleeps.sleep,
		now: func() time.Time { return time.Unix(1_700_000_000, 0) }}
	return client, &calls, sleeps
}

func TestGETRetriesServerErrorsWithBackoff(t *testing.T) {
	client, calls, sleeps := flakyServer(t, 2, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	head, err := client.DefaultHead(t.Context())
	if err != nil || head != strings.Repeat("a", 40) || calls.Load() != 3 {
		t.Fatalf("head=%q err=%v calls=%d", head, err, calls.Load())
	}
	delays := sleeps.all()
	if len(delays) != 2 || delays[0] < retryBaseDelay/2 || delays[0] > retryBaseDelay || delays[1] < retryBaseDelay || delays[1] > 2*retryBaseDelay {
		t.Fatalf("backoff = %v", delays)
	}
}

func TestGETGivesUpAfterMaxRetries(t *testing.T) {
	client, calls, _ := flakyServer(t, 100, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	client.Limits = config.Forge{MaxRetries: 2}
	var httpErr *HTTPError
	if _, err := client.DefaultHead(t.Context()); !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable || calls.Load() != 3 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	client.Limits = config.Forge{RetriesDisabled: true}
	calls.Store(0)
	if _, err := client.DefaultHead(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatalf("retries disabled: err=%v calls=%d", err, calls.Load())
	}
}

func TestRateLimitHonoursRetryAfter(t *testing.T) {
	client, calls, sleeps := flakyServer(t, 1, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if _, err := client.DefaultHead(t.Context()); err != nil || calls.Load() != 2 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	if delays := sleeps.all(); len(delays) != 1 || delays[0] != 7*time.Second {
		t.Fatalf("delays = %v", delays)
	}
}

func TestSecondaryRateLimitWaitsForReset(t *testing.T) {
	reset := time.Unix(1_700_000_000, 0).Add(20 * time.Second).Unix()
	client, calls, sleeps := flakyServer(t, 1, func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := client.DefaultHead(t.Context()); err != nil || calls.Load() != 2 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	if delays := sleeps.all(); len(delays) != 1 || delays[0] != 21*time.Second {
		t.Fatalf("delays = %v", delays)
	}
	// A secondary limit with no headers waits GitHub's advised minute.
	client, calls, sleeps = flakyServer(t, 1, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
	})
	if _, err := client.DefaultHead(t.Context()); err != nil || calls.Load() != 2 || sleeps.all()[0] != secondaryLimitWait {
		t.Fatalf("err=%v calls=%d delays=%v", err, calls.Load(), sleeps.all())
	}
}

func TestPermissionDeniedAndLongWaitsAreNotRetried(t *testing.T) {
	client, calls, _ := flakyServer(t, 1, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	})
	if _, err := client.DefaultHead(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatalf("plain 403 retried: err=%v calls=%d", err, calls.Load())
	}
	client, calls, sleeps := flakyServer(t, 1, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if _, err := client.DefaultHead(t.Context()); err == nil || calls.Load() != 1 || len(sleeps.all()) != 0 {
		t.Fatalf("wait past MaxRetryWait: err=%v calls=%d sleeps=%v", err, calls.Load(), sleeps.all())
	}
	// A Retry-After too large for a Duration means give up, not retry now.
	client, calls, sleeps = flakyServer(t, 1, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "9223372036854775807")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if _, err := client.DefaultHead(t.Context()); err == nil || calls.Load() != 1 || len(sleeps.all()) != 0 {
		t.Fatalf("overflowing Retry-After: err=%v calls=%d sleeps=%v", err, calls.Load(), sleeps.all())
	}
}

func TestRetryWaitStopsOnContextCancel(t *testing.T) {
	client, calls, _ := flakyServer(t, 100, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) })
	client.sleep = nil
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := client.DefaultHead(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %s calls=%d", err, time.Since(start), calls.Load())
	}
}

// A write is sent once. Pull request creation stays exactly-once because a
// lost or failed POST is recovered by reading forge state, not by resending.
func TestPOSTIsNeverRetried(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusTooManyRequests} {
		client, calls, sleeps := flakyServer(t, 100, func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(status)
		})
		_, err := client.getJSON(t.Context(), http.MethodPost, client.repoPath("/pulls"), map[string]string{"title": "t"})
		if err == nil || calls.Load() != 1 || len(sleeps.all()) != 0 {
			t.Fatalf("status %d: err=%v calls=%d", status, err, calls.Load())
		}
	}
}
