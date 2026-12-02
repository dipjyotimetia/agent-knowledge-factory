// Package otelx exports traces and metrics over OTLP. It is off unless
// OTEL_EXPORTER_OTLP_ENDPOINT is set. Spans carry the request id and the
// route. They do not carry queries, knowledge text or credentials.
package otelx

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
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

// Start installs the global tracer and meter when an OTLP endpoint is
// configured. The returned function flushes and shuts the exporters down.
// Without an endpoint it is a no-op, so tests and local processes export
// nothing.
func Start(ctx context.Context, service string) (func(context.Context) error, error) {
	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) == "" {
		return func(context.Context) error { return nil }, nil
	}
	res, err := resource.New(ctx, resource.WithAttributes(
		attribute.String("service.name", service),
		attribute.String("service.version", buildinfo.Version),
	))
	if err != nil {
		return nil, err
	}
	traces, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	metrics, err := otlpmetrichttp.New(ctx)
	if err != nil {
		_ = traces.Shutdown(ctx)
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traces), sdktrace.WithResource(res))
	reader := sdkmetric.NewPeriodicReader(metrics, sdkmetric.WithInterval(15*time.Second))
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
	otel.SetTracerProvider(provider)
	otel.SetMeterProvider(meter)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return func(ctx context.Context) error {
		err := provider.Shutdown(ctx)
		if merr := meter.Shutdown(ctx); err == nil {
			err = merr
		}
		return err
	}, nil
}

// Middleware records one span and one request counter per HTTP call. The
// span's request id is the X-Request-ID the API already assigned. The query
// string is not an attribute.
func Middleware(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	counter, _ := otel.Meter("akf").Int64Counter("akf.http.requests")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Pattern
		if route == "" {
			route = r.URL.Path
		}
		ctx, span := otel.Tracer("akf").Start(r.Context(), route)
		defer span.End()
		rec := &statusResponse{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r.WithContext(ctx))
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
