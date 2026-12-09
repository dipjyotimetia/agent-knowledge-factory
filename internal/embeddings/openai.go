package embeddings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// ErrSecret means a text matched a secret rule and was not sent.
var ErrSecret = errors.New("embedding text withheld")

// ErrRefused means the provider was not called.
var ErrRefused = errors.New("embedding request refused")

// ErrUnavailable means the provider was called and did not return usable
// vectors: the request failed in transport, the provider answered with a
// non-2xx status (StatusError) or the response was malformed.
var ErrUnavailable = errors.New("embedding provider unavailable")

// StatusError is a non-2xx answer from the provider. It carries only the
// status, never the response body.
type StatusError struct{ Status int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: provider status %d", ErrUnavailable, e.Status)
}

// ProviderStatus is the provider's HTTP status.
func (e *StatusError) ProviderStatus() int { return e.Status }

func (e *StatusError) Unwrap() error { return ErrUnavailable }

// OpenAICompatible posts to an OpenAI-compatible embeddings endpoint.
// BaseURL is the API root (https://api.openai.com/v1, an Azure deployment
// URL, or a loopback Ollama or vLLM /v1). The client appends /embeddings
// unless the path already ends there. Dimensions, Model and Version are the
// cache identity. APIKey is read from the environment at startup and is never
// written to a request error.
type OpenAICompatible struct {
	BaseURL string
	Model   string
	// Dimensions is sent as the dimensions field and is the stored width.
	Dimensions int
	Version    string
	APIKey     string
	// AuthHeader is "authorization" (Bearer) or "api-key" (Azure). Empty means
	// authorization.
	AuthHeader string
	// APIVersion is the Azure api-version query parameter. Empty omits it.
	APIVersion string
	// Batch is the maximum inputs in one request. Zero means 16.
	Batch int
	HTTP  *http.Client
	// AllowPersonalData sends text that policy.FindPII matches as it is.
	// False, the default, sends the redacted view (policy.RedactPII) instead.
	AllowPersonalData bool
	// AllowedHosts, when set, refuses a BaseURL whose host is not listed.
	AllowedHosts []string
}

// Spec names the remote embedding space. A new model version invalidates the
// cache because pending sections are those with no row for this spec.
func (o OpenAICompatible) Spec() index.EmbeddingSpec {
	version := o.Version
	if version == "" {
		version = "v1"
	}
	return index.EmbeddingSpec{Model: o.Model, Version: version, Dim: o.Dimensions}
}

// Embed posts texts in batches. A text that matches a secret rule refuses the
// whole call, so a secret is not sent beside clean text. The provider receives
// only text the redactor left unchanged.
func (o OpenAICompatible) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if o.APIKey == "" || o.Model == "" || o.Dimensions < 1 {
		return nil, fmt.Errorf("%w: provider is not configured", ErrRefused)
	}
	for _, text := range texts {
		if err := rejectSecret(text); err != nil {
			return nil, err
		}
	}
	texts = o.egress(texts)
	endpoint, err := o.endpoint()
	if err != nil {
		return nil, err
	}
	batch := o.Batch
	if batch <= 0 {
		batch = 16
	}
	batch = min(batch, 64)
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += batch {
		end := min(start+batch, len(texts))
		part, err := o.post(ctx, endpoint, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
	}
	return out, nil
}

// egress is the provider's view of the texts. A secret refuses the whole
// call (above); personal data is replaced with fixed markers so the section
// still gets a vector but the value never leaves the process. The vector is
// cached by section digest, so turning AllowPersonalData on later needs a new
// model_version to re-embed what was embedded redacted.
func (o OpenAICompatible) egress(texts []string) []string {
	if o.AllowPersonalData {
		return texts
	}
	var out []string
	for i, text := range texts {
		red := policy.RedactPII(text)
		if red != text && out == nil {
			out = append([]string{}, texts...)
		}
		if out != nil {
			out[i] = red
		}
	}
	if out == nil {
		return texts
	}
	return out
}

func (o OpenAICompatible) endpoint() (string, error) {
	if err := checkEndpoint(o.BaseURL); err != nil {
		return "", err
	}
	if err := config.CheckEgress("embeddings", o.BaseURL, o.AllowedHosts); err != nil {
		return "", fmt.Errorf("%w: %w", ErrRefused, err)
	}
	u, err := url.Parse(strings.TrimRight(o.BaseURL, "/"))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: base url is invalid", ErrRefused)
	}
	if !strings.HasSuffix(u.Path, "/embeddings") {
		u.Path = strings.TrimRight(u.Path, "/") + "/embeddings"
	}
	if o.APIVersion != "" {
		q := u.Query()
		q.Set("api-version", o.APIVersion)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func checkEndpoint(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: base url is invalid", ErrRefused)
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
	return fmt.Errorf("%w: base url must use https", ErrRefused)
}

type embedResponse struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
}

func (o OpenAICompatible) post(ctx context.Context, endpoint string, texts []string) ([][]float32, error) {
	payload := map[string]any{"model": o.Model, "input": texts, "dimensions": o.Dimensions}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(o.AuthHeader) {
	case "", "authorization":
		req.Header.Set("Authorization", "Bearer "+o.APIKey)
	case "api-key":
		req.Header.Set("api-key", o.APIKey)
	default:
		return nil, fmt.Errorf("%w: auth header is invalid", ErrRefused)
	}
	req.Header.Set("Content-Type", "application/json")
	client := o.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if client.CheckRedirect == nil {
		clone := *client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &clone
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, unavailable(ctx)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, unavailable(ctx)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{Status: resp.StatusCode}
	}
	var parsed embedResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("%w: provider response", ErrUnavailable)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("%w: provider response", ErrUnavailable)
	}
	out := make([][]float32, len(texts))
	for _, row := range parsed.Data {
		if row.Index < 0 || row.Index >= len(texts) || len(row.Embedding) != o.Dimensions || out[row.Index] != nil {
			return nil, fmt.Errorf("%w: provider response", ErrUnavailable)
		}
		out[row.Index] = row.Embedding
	}
	return out, nil
}

// unavailable is a transport or read failure. The transport error itself is
// dropped because a *url.Error carries the endpoint, but a cancelled or
// expired context is kept so callers can tell it from a provider failure.
func unavailable(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return fmt.Errorf("%w: provider unavailable", ErrUnavailable)
}
