package embeddings_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
)

func TestOpenAICompatiblePostsRedactedTextAndKeepsTheKey(t *testing.T) {
	var gotAuth, gotKey, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotKey = r.Header.Get("api-key")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		if r.URL.Path != "/v1/embeddings" || r.URL.Query().Get("api-version") != "" {
			t.Errorf("path %s query %s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []any{map[string]any{"index": 0, "embedding": []float32{0.1, 0.2}}},
		})
	}))
	t.Cleanup(srv.Close)
	p := embeddings.OpenAICompatible{BaseURL: srv.URL + "/v1", Model: "text-embedding-3-small", Dimensions: 2, APIKey: "sk-test-secret", HTTP: srv.Client()}
	vecs, err := p.Embed(context.Background(), []string{"ledger status is open"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 1 || len(vecs[0]) != 2 || gotAuth != "Bearer sk-test-secret" || gotKey != "" {
		t.Fatalf("vecs %v auth %q key %q", vecs, gotAuth, gotKey)
	}
	if !strings.Contains(gotBody, "ledger status is open") || strings.Contains(gotBody, "sk-test-secret") {
		t.Fatalf("body %s", gotBody)
	}
	if _, err := p.Embed(context.Background(), []string{"token sk-" + "abcdefghijklmnopqrstuvwxyz0123456789ABCD"}); err == nil {
		t.Fatal("a secret was sent")
	}
	if _, err := (embeddings.OpenAICompatible{BaseURL: "http://example.com/v1", Model: "m", Dimensions: 2, APIKey: "k"}).Embed(context.Background(), []string{"x"}); err == nil {
		t.Fatal("plain http to a public host was accepted")
	}
}

func TestAzureUsesAPIKeyAndVersion(t *testing.T) {
	var header, version string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Get("api-key")
		version = r.URL.Query().Get("api-version")
		if !strings.HasSuffix(r.URL.Path, "/embeddings") {
			t.Errorf("path %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": []float32{1, 0}}}})
	}))
	t.Cleanup(srv.Close)
	p := embeddings.OpenAICompatible{
		BaseURL: srv.URL + "/openai/deployments/embed", Model: "embed", Dimensions: 2,
		APIKey: "azure-secret", AuthHeader: "api-key", APIVersion: "2024-02-01", HTTP: srv.Client(),
	}
	if _, err := p.Embed(context.Background(), []string{"hello"}); err != nil {
		t.Fatal(err)
	}
	if header != "azure-secret" || version != "2024-02-01" {
		t.Fatalf("header %q version %q", header, version)
	}
	spec := p.Spec()
	if spec.Model != "embed" || spec.Dim != 2 || spec.Version != "v1" {
		t.Fatalf("%+v", spec)
	}
}

func TestHashingIsLocalAndVersioned(t *testing.T) {
	h := embeddings.Hashing{}
	vecs, err := h.Embed(t.Context(), []string{"event id", "event id"})
	if err != nil || len(vecs) != 2 || len(vecs[0]) != embeddings.HashDimensions {
		t.Fatal(err, len(vecs))
	}
	if vecs[0][0] != vecs[1][0] {
		t.Fatal("hashing is not stable")
	}
	if (embeddings.Hashing{Version: "v2"}).Spec().Version != "v2" {
		t.Fatal("version")
	}
	if _, err := h.Embed(t.Context(), []string{"ghp_abcdefghijklmnopqrstuvwxyz0123456789"}); err == nil {
		t.Fatal("secret hashed")
	}
}

func TestOpenAICompatibleWithholdsPersonalDataUnlessAllowed(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"index": 0, "embedding": []float32{0.1, 0.2}},
			map[string]any{"index": 1, "embedding": []float32{0.3, 0.4}},
		}})
	}))
	t.Cleanup(srv.Close)
	texts := []string{"refunds go to jane.doe@example.test or +44 20 7946 0958", "ledger status is open"}
	p := embeddings.OpenAICompatible{BaseURL: srv.URL + "/v1", Model: "m", Dimensions: 2, APIKey: "k", HTTP: srv.Client()}
	if vecs, err := p.Embed(context.Background(), texts); err != nil || len(vecs) != 2 {
		t.Fatalf("vecs %v err %v", vecs, err)
	}
	if strings.Contains(bodies[0], "jane.doe") || strings.Contains(bodies[0], "7946") || !strings.Contains(bodies[0], "[redacted-email]") ||
		!strings.Contains(bodies[0], "ledger status is open") {
		t.Fatalf("body %s", bodies[0])
	}
	if texts[0] != "refunds go to jane.doe@example.test or +44 20 7946 0958" {
		t.Fatal("the caller's slice was modified")
	}
	p.AllowPersonalData = true
	if _, err := p.Embed(context.Background(), texts); err != nil || !strings.Contains(bodies[1], "jane.doe@example.test") {
		t.Fatalf("allowed body %s err %v", bodies[1], err)
	}
}

func TestOpenAICompatibleRefusesAHostOutsideTheAllowlist(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": []float32{0.1, 0.2}}}})
	}))
	t.Cleanup(srv.Close)
	p := embeddings.OpenAICompatible{BaseURL: srv.URL + "/v1", Model: "m", Dimensions: 2, APIKey: "k", HTTP: srv.Client(), AllowedHosts: []string{"api.openai.com"}}
	if _, err := p.Embed(context.Background(), []string{"x"}); !errors.Is(err, embeddings.ErrRefused) || calls != 0 {
		t.Fatalf("err %v calls %d", err, calls)
	}
}

func TestOpenAICompatibleKeepsStatusAndCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "secret upstream detail", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	p := embeddings.OpenAICompatible{BaseURL: srv.URL + "/v1", Model: "m", Dimensions: 2, APIKey: "k", HTTP: srv.Client()}
	_, err := p.Embed(context.Background(), []string{"x"})
	status, ok := errors.AsType[*embeddings.StatusError](err)
	if !ok || status.ProviderStatus() != http.StatusForbidden || !errors.Is(err, embeddings.ErrUnavailable) || errors.Is(err, embeddings.ErrRefused) {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), "secret upstream detail") {
		t.Fatalf("body leaked: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Embed(ctx, []string{"x"}); !errors.Is(err, context.Canceled) || !errors.Is(err, embeddings.ErrUnavailable) {
		t.Fatalf("cancelled err %v", err)
	}
}
