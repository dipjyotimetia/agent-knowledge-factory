package api

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/otelx"
	"github.com/google/uuid"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{8,64}$`)

// routeInfo is shared by the request id, access log and route notes. A
// timed-out handler can note its route after the outer handler returned, so
// access is locked.
type routeInfo struct {
	mu      sync.Mutex
	pattern string
}

func (i *routeInfo) get() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.pattern
}

// set keeps the first registered route: a later "other" never replaces it.
func (i *routeInfo) set(route string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if route == telemetry.Other && i.pattern != "" {
		return
	}
	i.pattern = route
}

type routeContextKey struct{}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

// Unwrap lets http.NewResponseController reach the server's writer for
// deadlines and flushing.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// WriteHeader records the first final status only: net/http ignores (and
// logs) a later call, so the client saw the first one. An informational 1xx
// is not the final status.
func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 && status >= http.StatusOK {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

// Flush passes a flush through, so a streaming handler is not buffered by
// the access log wrapper.
func (r *statusRecorder) Flush() {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// Observe attaches a request id, an access log and HTTP metrics. Health,
// readiness and MCP stay on the same handler. The log never includes a query
// string or a header.
func Observe(log *slog.Logger, next http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return requestID(accessLog(log, next))
}

func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if !requestIDPattern.MatchString(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", id)
		info := &routeInfo{}
		ctx := context.WithValue(r.Context(), routeContextKey{}, info)
		ctx = context.WithValue(ctx, requestIDContextKey{}, id)
		ctx = context.WithValue(ctx, loggerContextKey{}, logFrom(ctx).With("request_id", id))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func logFrom(ctx context.Context) *slog.Logger {
	if log, ok := ctx.Value(loggerContextKey{}).(*slog.Logger); ok && log != nil {
		return log
	}
	return slog.Default()
}

type requestIDContextKey struct{}

// logError records a failure that the handler answers with a generic status,
// with the request id the response carries, so the cause can be found from
// the access log line.
func (s *Server) logError(r *http.Request, msg string, err error) {
	id, _ := r.Context().Value(requestIDContextKey{}).(string)
	s.log.Error(msg, "err", err, "request_id", id)
}

type loggerContextKey struct{}

func accessLog(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		route := telemetry.HTTPRoute(r.Pattern)
		if info, ok := r.Context().Value(routeContextKey{}).(*routeInfo); ok && info.get() != "" {
			route = info.get()
		}
		id := w.Header().Get("X-Request-ID")
		log.Info("http",
			"request_id", id,
			"method", r.Method,
			"route", route,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"bytes", rec.bytes,
		)
		telemetry.HTTPRequests.Inc(route, r.Method, telemetry.CodeClass(rec.status))
		telemetry.HTTPRequestSeconds.Observe(time.Since(start).Seconds(), route)
	})
}

// noteRoute records the matched pattern. Handlers call it when the mux has
// set r.Pattern, which is the pattern rather than the raw path.
func noteRoute(r *http.Request) {
	if r.Pattern == "" {
		return
	}
	route := telemetry.HTTPRoute(r.Pattern)
	otelx.SetRoute(r.Context(), route)
	if info, ok := r.Context().Value(routeContextKey{}).(*routeInfo); ok {
		info.set(route)
	}
}
