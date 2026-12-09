package publish

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// Retry policy for GitHub reads.
//
// Only GET is retried. A POST (tree, commit, ref, pull request, GraphQL) is
// sent once: a lost or failed write is recovered by the caller reading the
// forge state again (createPinnedPull lists the branch's pull requests and
// reuses an existing ref), never by sending the write a second time.
const (
	retryBaseDelay = 500 * time.Millisecond
	retryMaxDelay  = 30 * time.Second
	// secondaryLimitWait is GitHub's advice when a secondary rate limit
	// response carries neither Retry-After nor a reset time.
	secondaryLimitWait = time.Minute
	// peekLimit bounds how much of a 403 body is read to recognise a
	// secondary rate limit.
	peekLimit = 64 << 10
)

func (g *GitHub) limits() config.Forge { return g.Limits.Normalized() }

// send performs one logical request. An idempotent GET is retried with
// exponential backoff and jitter after a network error or a 5xx, and after a
// 403 or 429 rate limit for the time GitHub asks (Retry-After or
// x-ratelimit-reset), as long as that wait is within MaxRetryWait. The caller
// closes the returned body. client overrides g.HTTP when not nil.
func (g *GitHub) send(ctx context.Context, method, path string, body any, client *http.Client) (*http.Response, error) {
	if err := allowedCall(method, path, body); err != nil {
		telemetry.GitHubRequests.Inc(method, "refused")
		return nil, err
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	if client == nil {
		client = g.HTTP
	}
	if client == nil {
		client = &http.Client{Timeout: GitHubTimeout()}
	}
	limits := g.limits()
	retries := 0
	if method == http.MethodGet {
		retries = limits.MaxRetries
	}
	for attempt := 0; ; attempt++ {
		token := g.Token
		if g.Tokens != nil {
			var err error
			token, err = g.Tokens.Token(ctx)
			if err != nil {
				return nil, err
			}
		}
		var buf io.Reader
		if payload != nil {
			buf = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.BaseURL, "/")+path, buf)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			telemetry.GitHubRequests.Inc(method, "error")
			if attempt >= retries || ctx.Err() != nil {
				return nil, err
			}
			if err := g.wait(ctx, g.backoff(attempt, limits.MaxRetryWait)); err != nil {
				return nil, err
			}
			continue
		}
		if attempt >= retries {
			return resp, nil
		}
		delay, retry := g.retryDelay(resp, attempt, limits.MaxRetryWait)
		if !retry {
			return resp, nil
		}
		telemetry.GitHubRequests.Inc(method, "error")
		_, _ = io.CopyN(io.Discard, resp.Body, peekLimit)
		_ = resp.Body.Close()
		if err := g.wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// retryDelay says whether a response is worth retrying and after how long.
// A wait GitHub asks for that is longer than maxWait is not retried: the
// caller sees the 403 or 429 and the durable operation retries later.
func (g *GitHub) retryDelay(resp *http.Response, attempt int, maxWait time.Duration) (time.Duration, bool) {
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if d, ok := g.retryAfter(resp.Header); ok {
			return d, d <= maxWait
		}
		return g.backoff(attempt, maxWait), true
	case http.StatusTooManyRequests, http.StatusForbidden:
		if d, ok := g.retryAfter(resp.Header); ok {
			return d, d <= maxWait
		}
		if d, ok := g.rateLimitReset(resp.Header); ok {
			return d, d <= maxWait
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return max(g.backoff(attempt, maxWait), time.Second), true
		}
		if secondaryRateLimit(resp) {
			return secondaryLimitWait, secondaryLimitWait <= maxWait
		}
	}
	return 0, false
}

// retryAfter parses Retry-After as seconds or an HTTP date.
func (g *GitHub) retryAfter(h http.Header) (time.Duration, bool) {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 {
		// Clamp before multiplying so a huge value saturates instead of
		// overflowing to a negative wait; the caller then gives up.
		return time.Duration(min(seconds, int64(math.MaxInt64/time.Second))) * time.Second, true
	}
	if at, err := http.ParseTime(raw); err == nil {
		return max(at.Sub(g.clock()), 0), true
	}
	return 0, false
}

// rateLimitReset applies only when the primary quota is spent.
func (g *GitHub) rateLimitReset(h http.Header) (time.Duration, bool) {
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) != "0" {
		return 0, false
	}
	reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64)
	if err != nil || reset <= 0 {
		return 0, false
	}
	// One second of margin for clock skew between GitHub and the worker.
	return max(time.Unix(reset, 0).Sub(g.clock())+time.Second, time.Second), true
}

// secondaryRateLimit reads the start of a 403 body and puts it back, so the
// caller still sees the whole response.
func secondaryRateLimit(resp *http.Response) bool {
	peek, err := io.ReadAll(io.LimitReader(resp.Body, peekLimit))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peek), resp.Body), resp.Body}
	if err != nil {
		return false
	}
	return bytes.Contains(bytes.ToLower(peek), []byte("secondary rate limit"))
}

// backoff is exponential with jitter in [d/2, d], capped by maxWait.
func (g *GitHub) backoff(attempt int, maxWait time.Duration) time.Duration {
	d := retryBaseDelay << min(attempt, 10)
	d = min(d, retryMaxDelay, maxWait)
	half := d / 2
	if half <= 0 {
		return d
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(half)+1))
	if err != nil {
		return d
	}
	return half + time.Duration(n.Int64())
}

func (g *GitHub) wait(ctx context.Context, d time.Duration) error {
	if g.sleep != nil {
		return g.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (g *GitHub) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}
