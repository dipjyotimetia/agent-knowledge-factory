// Package otelx exports traces and metrics over OTLP. It is off unless
// OTEL_EXPORTER_OTLP_ENDPOINT is set. Spans carry the request id and the
// route. They do not carry queries, knowledge text or credentials.
package otelx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Start installs the global tracer and meter when lookup reports an OTLP
// endpoint (OTEL_EXPORTER_OTLP_ENDPOINT). The returned function flushes and
// shuts the exporters down. Without an endpoint it is a no-op, so tests and
// local processes export nothing. The exporters themselves read the standard
// OTEL_EXPORTER_OTLP_* variables from the process environment, as the
// OpenTelemetry SDK does.
func Start(ctx context.Context, service string, lookup func(string) string) (func(context.Context) error, error) {
	if lookup == nil || strings.TrimSpace(lookup("OTEL_EXPORTER_OTLP_ENDPOINT")) == "" {
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx, resource.WithAttributes(
		attribute.String("service.name", service),
		attribute.String("service.version", buildinfo.Version),
	))
	if err != nil {
		return nil, fmt.Errorf("otel resource: %w", err)
	}
	traces, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("otlp trace exporter: %w", err)
	}
	metrics, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("otlp metric exporter: %w", errors.Join(err, traces.Shutdown(ctx)))
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traces), sdktrace.WithResource(res), sdktrace.WithSampler(sampler()))
	reader := sdkmetric.NewPeriodicReader(metrics, sdkmetric.WithInterval(15*time.Second))
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
	otel.SetTracerProvider(provider)
	otel.SetMeterProvider(meter)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return func(ctx context.Context) error {
		return errors.Join(provider.Shutdown(ctx), meter.Shutdown(ctx))
	}, nil
}

// sampler samples every request. A remote caller's sampled flag must not
// turn tracing off, so requests, including refused ones, are recorded
// whatever the incoming traceparent says. The remote context only supplies
// the trace and parent IDs.
func sampler() sdktrace.Sampler {
	return sdktrace.ParentBased(sdktrace.AlwaysSample(),
		sdktrace.WithRemoteParentNotSampled(sdktrace.AlwaysSample()))
}

// Middleware records one span and one request counter per HTTP call. The
// span's request id is the X-Request-ID the API already assigned. The query
// string is not an attribute. The route label is a registered pattern or
// "other", never the raw path: handlers report the matched pattern with
// SetRoute, because the mux sets it on a request copy this outermost handler
// never sees.
func Middleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	counter, _ := otel.Meter("akf").Int64Counter("akf.http.requests")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holder := &routeHolder{}
		// A caller's traceparent makes this span its child. Only the trace
		// context is read: Start installs the W3C trace context propagator
		// alone, so no baggage is accepted from the request.
		parent := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("akf").Start(context.WithValue(parent, routeKey{}, holder), "HTTP "+r.Method)
		defer span.End()
		rec := &statusResponse{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r.WithContext(ctx))
		route := holder.get()
		if route == telemetry.Other {
			span.SetName(r.Method + " " + route)
		} else {
			span.SetName(route) // a registered pattern already starts with the method
		}
		id := rec.Header().Get("X-Request-ID")
		span.SetAttributes(
			attribute.String("http.route", route),
			attribute.Int("http.status_code", rec.status),
			attribute.String("akf.request_id", id),
		)
		if counter != nil {
			counter.Add(ctx, 1, metric.WithAttributes(
				attribute.String("http.route", route),
				attribute.String("http.status_class", statusClass(rec.status)),
			))
		}
	})
}

type routeKey struct{}

type routeHolder struct {
	mu    sync.Mutex
	route string
}

func (h *routeHolder) get() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return telemetry.HTTPRoute(h.route)
}

// SetRoute records the matched route pattern for the request whose context
// came from Middleware. Only a pattern registered with telemetry.HTTPRoute is
// kept, so the label set stays bounded. Outside Middleware it does nothing.
func SetRoute(ctx context.Context, pattern string) {
	holder, ok := ctx.Value(routeKey{}).(*routeHolder)
	if !ok || telemetry.HTTPRoute(pattern) == telemetry.Other {
		return
	}
	holder.mu.Lock()
	holder.route = pattern
	holder.mu.Unlock()
}

func statusClass(code int) string {
	if code < 100 || code > 599 {
		return "other"
	}
	return strconv.Itoa(code/100) + "xx"
}

type statusResponse struct {
	http.ResponseWriter
	status int
}

func (s *statusResponse) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.NewResponseController reach the server's writer for
// deadlines and flushing.
func (s *statusResponse) Unwrap() http.ResponseWriter { return s.ResponseWriter }
