package otelx_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestMiddlewareLabelsUnmatchedPathsOtherAndUnwraps(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	var flushErr error
	h := otelx.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flushErr = http.NewResponseController(w).Flush()
		if r.URL.Path == "/v1/search" {
			otelx.SetRoute(r.Context(), "GET /v1/search")
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	for _, path := range []string{"/x1", "/x2/abc", "/v1/search"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if flushErr != nil || !rec.Flushed {
			t.Fatalf("flush through the middleware: err %v flushed %v", flushErr, rec.Flushed)
		}
	}
	var names []string
	for _, span := range spans.Ended() {
		names = append(names, span.Name())
	}
	want := []string{"GET other", "GET other", "GET /v1/search"}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("span names %v, want %v", names, want)
	}
}

// A W3C traceparent from the caller makes the request span a child in the
// caller's trace.
func TestMiddlewareContinuesIncomingTrace(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previous, previousProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		otel.SetTextMapPropagator(previousProp)
	})
	h := otelx.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("baggage", "role=admin")
	h.ServeHTTP(httptest.NewRecorder(), req)
	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("%d spans", len(ended))
	}
	got := ended[0]
	if got.SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id %s", got.SpanContext().TraceID())
	}
	if got.Parent().SpanID().String() != "00f067aa0ba902b7" || !got.Parent().IsRemote() {
		t.Fatalf("parent %+v", got.Parent())
	}
	// Without a traceparent the span starts a new trace.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/search", nil))
	if root := spans.Ended()[1]; root.Parent().IsValid() {
		t.Fatalf("a request without traceparent has parent %+v", root.Parent())
	}
}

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
	shutdown, err := otelx.Start(t.Context(), "factoryd-test", os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "sk-live-abcdefghijklmnopqrstuvwxyz"
	h := otelx.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otelx.SetRoute(r.Context(), "GET /v1/search")
		w.Header().Set("X-Request-ID", "req-12345678")
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/search?q="+secret, nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if err := shutdown(t.Context()); err != nil {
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

// A caller cannot switch tracing off: a traceparent whose sampled flag is
// clear still yields a recorded, sampled span in the caller's trace.
func TestRemoteNotSampledFlagIsIgnored(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans), sdktrace.WithSampler(otelx.Sampler()))
	previous, previousProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		otel.SetTextMapPropagator(previousProp)
	})
	h := otelx.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00")
	h.ServeHTTP(httptest.NewRecorder(), req)
	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("an unsampled traceparent suppressed the span: %d spans", len(ended))
	}
	if !ended[0].SpanContext().IsSampled() {
		t.Fatal("the request span is not sampled")
	}
	if ended[0].SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id %s", ended[0].SpanContext().TraceID())
	}
}
