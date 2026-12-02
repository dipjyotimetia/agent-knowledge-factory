package otelx_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
)

func TestOTLPExportCarriesTheRequestIDAndNotTheQuery(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	shutdown, err := otelx.Start(context.Background(), "factoryd-test")
	if err != nil {
		t.Fatal(err)
	}
	const secret = "sk-live-abcdefghijklmnopqrstuvwxyz"
	h := otelx.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "req-12345678")
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q="+secret, nil)
	req.Pattern = "GET /v1/search"
	h.ServeHTTP(httptest.NewRecorder(), req)
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(bodies, "")
	if len(paths) == 0 {
		t.Fatal("no otlp export")
	}
	sawTrace := false
	for _, p := range paths {
		if p == "/v1/traces" || p == "/v1/metrics" {
			sawTrace = true
		}
	}
	if !sawTrace {
		t.Fatalf("paths %v", paths)
	}
	if strings.Contains(joined, secret) || strings.Contains(joined, "q=") {
		t.Fatal("query or secret was exported")
	}
	if !strings.Contains(joined, "req-12345678") {
		t.Fatal("request id was not exported")
	}
}
