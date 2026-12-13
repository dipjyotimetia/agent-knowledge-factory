// Package model is the optional chat-completions adapter.
// The banking demo does not require it. Tests use a fake HTTP server.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

var _ curator.Completer = (*OpenAI)(nil)

// checkEndpoint requires TLS, except for a loopback test server.
func checkEndpoint(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: model base url is invalid", ErrRefused)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		switch u.Hostname() {
		case "127.0.0.1", "::1", "localhost":
			return nil
		}
	}
	return fmt.Errorf("%w: model base url must use https", ErrRefused)
}

// Provider completes a bounded prompt. It is the curator's provider
// interface. A Provider cannot choose a tool, a host or a credential.
type Provider = curator.Completer

// Request is model input. It must not contain golden answers, secrets or raw
// traces. The curator redacts and bounds it before this point.
type Request = curator.CompletionRequest

// Response is model output plus the provider's token counts.
type Response = curator.CompletionResponse

// StatusError is a non-200 provider reply. The curator retries 429 and 5xx a
// bounded number of times and abstains on any other status. RetryAfter is
// the provider's Retry-After header, when it sent a valid one.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("model status %d", e.Status) }

// ProviderStatus exposes the HTTP status to the curator.
func (e *StatusError) ProviderStatus() int { return e.Status }

// RetryDelay is how long the provider asked the caller to wait.
func (e *StatusError) RetryDelay() time.Duration { return e.RetryAfter }

var (
	_ curator.ProviderError = (*StatusError)(nil)
	_ curator.RetryAfter    = (*StatusError)(nil)
)

// maxRetryAfter caps a provider's Retry-After; the curator's wall budget
// bounds it further.
const maxRetryAfter = 10 * time.Minute

// retryAfter parses a Retry-After header: delta seconds or an HTTP date. An
// absent, malformed or past value is zero.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(header); err == nil {
		// Clamp before multiplying: a huge value would overflow to negative.
		d = time.Duration(min(max(secs, 0), int(maxRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(header); err == nil {
		d = at.Sub(now)
	}
	return min(max(d, 0), maxRetryAfter)
}

// ErrRefused means the adapter would not send the request.
var ErrRefused = errors.New("model request refused before sending")

// preflight is every check an adapter makes before a prompt leaves the
// process: a TLS endpoint, the egress allowlist, no secret and, unless the
// workspace allows it, no personal data. Each adapter calls it first.
func preflight(base string, allowedHosts []string, allowPersonalData bool, req Request) error {
	if err := checkEndpoint(base); err != nil {
		return err
	}
	if err := config.CheckEgress("model", base, allowedHosts); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}
	prompt := req.System + "\n" + req.User
	if len(policy.ScanSecrets("prompt", prompt)) > 0 {
		return fmt.Errorf("%w: prompt matches a secret pattern", ErrRefused)
	}
	if !allowPersonalData && policy.ContainsPII(prompt) {
		return fmt.Errorf("%w: prompt contains personal data", ErrRefused)
	}
	return nil
}

// noRedirect returns a copy of client that never follows a redirect, so a
// credential cannot follow one to another host.
func noRedirect(client *http.Client) *http.Client {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// OpenAI talks to a Chat Completions compatible endpoint.
type OpenAI struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
	// AllowPersonalData lets a prompt that policy.FindPII matches be sent.
	// False refuses it: the curator masks personal data before this point,
	// so a refusal means a caller skipped that step.
	AllowPersonalData bool
	// AllowedHosts, when set, refuses a BaseURL whose host is not listed.
	AllowedHosts []string
}

// defaultTimeout bounds one non-streaming completion of up to
// HardMaxOutputTokens tokens. The curator's context deadline, from the
// attempt's remaining wall budget, cuts a call off sooner.
const defaultTimeout = 2 * time.Minute

func (o *OpenAI) httpClient() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return &http.Client{Timeout: defaultTimeout}
}

// Name returns the configured model id.
func (o *OpenAI) Name() string {
	if o.Model == "" {
		return "unset"
	}
	return o.Model
}

// Complete posts one chat completion and returns the message text.
func (o *OpenAI) Complete(ctx context.Context, req Request) (Response, error) {
	if o.APIKey == "" {
		return Response{}, errors.New("model api key is not configured")
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = 800
	}
	req.MaxTokens = min(req.MaxTokens, curator.HardMaxOutputTokens)
	if err := preflight(o.BaseURL, o.AllowedHosts, o.AllowPersonalData, req); err != nil {
		return Response{}, err
	}
	payload := map[string]any{
		"model": o.Name(),
		"messages": []map[string]string{
			{"role": "system", "content": req.System},
			{"role": "user", "content": req.User},
		},
		"max_tokens":  req.MaxTokens,
		"temperature": 0,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.BaseURL, "/")+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	// The credential must never follow a redirect to another host.
	resp, err := noRedirect(o.httpClient()).Do(httpReq)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Response{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Response{}, &StatusError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}
	var decoded struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	// A 200 the adapter cannot read (truncated, malformed, no choices) is a
	// provider fault, not a refusal: the curator retries it like an outage.
	if err := json.Unmarshal(body, &decoded); err != nil {
		return Response{}, fmt.Errorf("%w: malformed reply", curator.ErrUnavailable)
	}
	if len(decoded.Choices) == 0 {
		return Response{}, fmt.Errorf("%w: model returned no choices", curator.ErrUnavailable)
	}
	o.recordUsage(ctx, decoded.Usage.PromptTokens, decoded.Usage.CompletionTokens)
	return Response{
		Text:         decoded.Choices[0].Message.Content,
		InputTokens:  decoded.Usage.PromptTokens,
		OutputTokens: decoded.Usage.CompletionTokens,
	}, nil
}

// tokenUsage follows the OpenTelemetry gen_ai.client.token.usage convention.
// Attributes carry the token type and the configured model id, never content.
// It is created on first use. If the meter refuses the instrument, usage is
// not recorded: a metric must never fail a model call.
var tokenUsage = sync.OnceValue(func() metric.Int64Histogram {
	h, err := otel.Meter("akf").Int64Histogram("gen_ai.client.token.usage",
		metric.WithUnit("{token}"), metric.WithDescription("Input and output tokens used by model calls."))
	if err != nil {
		slog.Warn("model token usage metric unavailable", "error", err)
		return noop.Int64Histogram{}
	}
	return h
})

func (o *OpenAI) recordUsage(ctx context.Context, input, output int) {
	recordUsage(ctx, o.Name(), map[string]int{"input": input, "output": output})
}

// recordUsage records token counts by type for one model id.
func recordUsage(ctx context.Context, model string, counts map[string]int) {
	usage := tokenUsage()
	for kind, n := range counts {
		if n <= 0 {
			continue
		}
		usage.Record(ctx, int64(n), metric.WithAttributes(
			attribute.String("gen_ai.token.type", kind),
			attribute.String("gen_ai.request.model", model),
		))
	}
}
