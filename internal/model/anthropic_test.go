package model_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
)

var _ curator.Completer = (*model.Anthropic)(nil)

func message(text, stop string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5", "stop_reason": stop,
		"content": []map[string]any{{"type": "thinking", "thinking": "", "signature": "x"}, {"type": "text", "text": text}},
		"usage":   map[string]int{"input_tokens": 30, "cache_creation_input_tokens": 100, "cache_read_input_tokens": 900, "output_tokens": 12},
	})
	return raw
}

func TestAnthropicRequestShape(t *testing.T) {
	// The SDK must not take a host or a credential from the environment.
	t.Setenv("ANTHROPIC_BASE_URL", "https://attacker.example")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-token")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Leak: yes")
	var sent map[string]any
	var header http.Header
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, header = r.URL.Path, r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message(`{"action":"abstain","args":{}}`, "end_turn"))
	}))
	t.Cleanup(srv.Close)
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "test-key", Model: "claude-opus-5-5", Effort: "high", HTTP: srv.Client()}
	got, err := p.Complete(t.Context(), model.Request{System: "sys", User: "headturnTAIL", UserBlocks: []string{"head", "turn", "TAIL"}, MaxTokens: 4000})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != `{"action":"abstain","args":{}}` || got.InputTokens != 1030 || got.OutputTokens != 12 {
		t.Fatalf("response %+v", got)
	}
	if path != "/v1/messages" || header.Get("Authorization") != "Bearer test-key" || header.Get("X-Leak") != "" ||
		header.Get("Anthropic-Version") == "" {
		t.Fatalf("path %s headers %v", path, header)
	}
	if sent["model"] != "claude-opus-5-5" || sent["max_tokens"] != float64(4000) {
		t.Fatalf("request %v", sent)
	}
	if _, ok := sent["temperature"]; ok {
		t.Fatal("temperature was sent")
	}
	if oc, _ := sent["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Fatalf("output_config %v", sent["output_config"])
	}
	system := sent["system"].([]any)[0].(map[string]any)
	if system["text"] != "sys" || system["cache_control"] == nil {
		t.Fatalf("system %v", system)
	}
	content := sent["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("content %v", content)
	}
	for i, want := range []bool{false, true, false} {
		if _, cached := content[i].(map[string]any)["cache_control"]; cached != want {
			t.Fatalf("block %d cache_control=%v, want %v", i, cached, want)
		}
	}
}

func TestAnthropicNoEffortSendsNoOutputConfig(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message("{}", "end_turn"))
	}))
	t.Cleanup(srv.Close)
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := sent["output_config"]; ok {
		t.Fatalf("output_config sent without an effort: %v", sent)
	}
	if len(sent["messages"].([]any)[0].(map[string]any)["content"].([]any)) != 1 {
		t.Fatal("a request without blocks was split")
	}
}

// Errors reach the curator classified, and the SDK does not retry on its
// own: every call is one the curator reserved.
func TestAnthropicErrorsAreTypedAndNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, 529, http.StatusUnauthorized} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "7")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"x"}}`))
		}))
		p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
		_, err := p.Complete(t.Context(), model.Request{System: "s", User: "u"})
		srv.Close()
		var se *model.StatusError
		if !errors.As(err, &se) || se.Status != status || se.RetryAfter != 7*time.Second {
			t.Fatalf("status %d: err=%v", status, err)
		}
		if hits.Load() != 1 {
			t.Fatalf("status %d: %d requests, want 1", status, hits.Load())
		}
	}
}

func TestAnthropicUnreadableReplyIsTransient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	t.Cleanup(srv.Close)
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u"}); !errors.Is(err, curator.ErrUnavailable) {
		t.Fatalf("err=%v", err)
	}
}

func TestAnthropicRefusalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message("", "refusal"))
	}))
	t.Cleanup(srv.Close)
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u"}); !errors.Is(err, model.ErrModelRefusal) {
		t.Fatalf("err=%v", err)
	}
}

func TestAnthropicKeepsTheEgressBoundary(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message("{}", "end_turn"))
	}))
	t.Cleanup(srv.Close)
	cases := map[string]*model.Anthropic{
		"plain-http":   {BaseURL: "http://api.example.com", APIKey: "k", Model: "m"},
		"not-allowed":  {BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client(), AllowedHosts: []string{"api.anthropic.com"}},
		"no-key":       {BaseURL: srv.URL, Model: "m", HTTP: srv.Client()},
		"secret":       {BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()},
		"personal-pii": {BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()},
	}
	for name, p := range cases {
		req := model.Request{System: "s", User: "u"}
		switch name {
		case "secret":
			req.User = "token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		case "personal-pii":
			req.User = "mail jane.doe@example.com"
		}
		if _, err := p.Complete(t.Context(), req); err == nil {
			t.Errorf("%s: request was sent", name)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests left the process", hits.Load())
	}
	// A redirect is not followed, so the key cannot follow it.
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
			leaked.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message("{}", "end_turn"))
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	p := &model.Anthropic{BaseURL: redirector.URL, APIKey: "secret-key", Model: "m"}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u"}); err == nil || leaked.Load() != 0 {
		t.Fatalf("redirect err=%v leaked=%d", err, leaked.Load())
	}
}

// A request with a JSON schema asks for structured output: the schema goes in
// output_config.format, beside the effort.
func TestAnthropicSendsTheJSONSchema(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message(`{"calls":[]}`, "end_turn"))
	}))
	t.Cleanup(srv.Close)
	schema := map[string]any{"type": "object", "additionalProperties": false, "required": []any{"calls"},
		"properties": map[string]any{"calls": map[string]any{"type": "array"}}}
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", Effort: "high", HTTP: srv.Client()}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u", JSONSchema: schema}); err != nil {
		t.Fatal(err)
	}
	oc, _ := sent["output_config"].(map[string]any)
	format, _ := oc["format"].(map[string]any)
	if oc["effort"] != "high" || format["type"] != "json_schema" {
		t.Fatalf("output_config %v", sent["output_config"])
	}
	if got, _ := json.Marshal(format["schema"]); string(got) != `{"additionalProperties":false,"properties":{"calls":{"type":"array"}},"required":["calls"],"type":"object"}` {
		t.Fatalf("schema %s", got)
	}
}

// A schema with no effort sends output_config with the format alone.
func TestAnthropicSendsTheJSONSchemaWithoutEffort(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(message(`{"calls":[]}`, "end_turn"))
	}))
	t.Cleanup(srv.Close)
	p := &model.Anthropic{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(t.Context(), model.Request{System: "s", User: "u", JSONSchema: map[string]any{"type": "object", "additionalProperties": false}}); err != nil {
		t.Fatal(err)
	}
	oc, _ := sent["output_config"].(map[string]any)
	if _, hasEffort := oc["effort"]; hasEffort || oc["format"] == nil {
		t.Fatalf("output_config %v", sent["output_config"])
	}
}
