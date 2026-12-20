package model

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

var _ curator.Completer = (*Anthropic)(nil)

// ErrModelRefusal is a reply the model declined to give (stop reason
// refusal). The curator treats it like any other refusal: the attempt
// abstains and is not retried automatically. It is curator.ErrModelRefusal.
var ErrModelRefusal = curator.ErrModelRefusal

// Anthropic talks to the Claude Messages API through the official SDK.
//
// It keeps the same boundary as OpenAI: TLS only, the egress allowlist, no
// redirect, no prompt that matches a secret or personal-data pattern. The SDK
// is built without environment defaults, so no variable in the worker's
// environment can change the host, the credential or the headers, and with no
// retries, so every provider call is one the curator reserved and counted.
type Anthropic struct {
	BaseURL string
	APIKey  string
	Model   string
	// Effort is the output_config effort level (low, medium, high, xhigh,
	// max). Empty uses the model's default.
	Effort string
	HTTP   *http.Client
	// AllowPersonalData lets a prompt that policy.FindPII matches be sent.
	AllowPersonalData bool
	// AllowedHosts, when set, refuses a BaseURL whose host is not listed.
	AllowedHosts []string
}

// anthropicTimeout bounds one non-streaming completion. Thinking models can
// spend minutes on one reply; the attempt's wall deadline cuts it sooner.
const anthropicTimeout = 5 * time.Minute

// Name returns the configured model id.
func (a *Anthropic) Name() string {
	if a.Model == "" {
		return "unset"
	}
	return a.Model
}

func (a *Anthropic) client() anthropic.Client {
	hc := a.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: anthropicTimeout}
	}
	return anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(strings.TrimRight(a.BaseURL, "/")+"/"),
		option.WithAPIKey(a.APIKey),
		option.WithHTTPClient(noRedirect(hc)),
		option.WithMaxRetries(0),
	)
}

// Complete sends one Messages request. The system prompt and every stable
// user block are cache breakpoints, so the calls of one attempt reread the
// transcript from the prompt cache instead of paying for it again.
func (a *Anthropic) Complete(ctx context.Context, req Request) (Response, error) {
	if a.APIKey == "" {
		return Response{}, errors.New("model api key is not configured")
	}
	if req.MaxTokens <= 0 {
		req.MaxTokens = curator.DefaultOutputTokens
	}
	req.MaxTokens = min(req.MaxTokens, curator.HardMaxOutputTokens)
	if err := preflight(a.BaseURL, a.AllowedHosts, a.AllowPersonalData, req); err != nil {
		return Response{}, err
	}
	params := anthropic.MessageNewParams{
		Model:     anthropic.Model(a.Name()),
		MaxTokens: int64(req.MaxTokens),
		System:    []anthropic.TextBlockParam{{Text: req.System, CacheControl: anthropic.NewCacheControlEphemeralParam()}},
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(userContent(req)...)},
	}
	if a.Effort != "" {
		params.OutputConfig.Effort = anthropic.OutputConfigEffort(a.Effort)
	}
	if req.JSONSchema != nil {
		params.OutputConfig.Format = anthropic.JSONOutputFormatParam{Schema: req.JSONSchema}
	}
	client := a.client()
	msg, err := client.Messages.New(ctx, params)
	if err != nil {
		return Response{}, providerError(err)
	}
	if msg.StopReason == anthropic.StopReasonRefusal {
		return Response{}, ErrModelRefusal
	}
	var text strings.Builder
	for _, block := range msg.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	u := msg.Usage
	// Cached input is still input the model read, so the budget counts it.
	input := int(u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens)
	recordUsage(ctx, a.Name(), map[string]int{"input": input, "output": int(u.OutputTokens), "cache_read": int(u.CacheReadInputTokens)})
	return Response{Text: text.String(), InputTokens: input, OutputTokens: int(u.OutputTokens)}, nil
}

// userContent renders the user message. With blocks, each one is a content
// block and the last stable block is a cache breakpoint; the final block,
// which changes on every call, comes after it.
func userContent(req Request) []anthropic.ContentBlockParamUnion {
	if len(req.UserBlocks) < 2 {
		return []anthropic.ContentBlockParamUnion{anthropic.NewTextBlock(req.User)}
	}
	out := make([]anthropic.ContentBlockParamUnion, 0, len(req.UserBlocks))
	last := len(req.UserBlocks) - 2
	for i, text := range req.UserBlocks {
		if text == "" {
			continue
		}
		block := anthropic.TextBlockParam{Text: text}
		if i == last {
			block.CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
		out = append(out, anthropic.ContentBlockParamUnion{OfText: &block})
	}
	return out
}

// providerError maps an SDK error to the curator's classes: an HTTP status
// becomes a StatusError (429 and 5xx are retried, the rest refuse), a network
// or context error passes through as transient, and a reply the SDK could not
// read is a provider fault, retried like an outage, as in the OpenAI adapter.
func providerError(err error) error {
	if apiErr, ok := errors.AsType[*anthropic.Error](err); ok {
		se := &StatusError{Status: apiErr.StatusCode}
		if apiErr.Response != nil {
			se.RetryAfter = retryAfter(apiErr.Response.Header.Get("Retry-After"), time.Now())
		}
		return se
	}
	if _, ok := errors.AsType[net.Error](err); ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: unreadable reply", curator.ErrUnavailable)
}
