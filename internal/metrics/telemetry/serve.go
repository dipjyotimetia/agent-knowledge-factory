package telemetry

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
)

// ErrExposed is returned for a scrape address that would publish process
// counters to the network without a bearer token.
var ErrExposed = errors.New("telemetry: a scrape address that is not loopback needs AKF_METRICS_TOKEN")

// CheckAddress refuses an address that is reachable beyond this host unless a
// bearer token is set. The counters are low-cardinality and carry no
// identifier, but they are still operational detail, so the endpoint is off
// unless an address is given and is authenticated or loopback only.
func CheckAddress(addr, token string) error {
	if addr == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if token != "" {
		return nil
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return ErrExposed
}

// Health is the readiness check for the scrape port. Ready is nil when the
// process has nothing to check. The response never includes the error.
type Health struct {
	Ready func(ctx context.Context) error
}

// Handler serves /healthz, /readyz and the registry at /metrics. The token
// guards /metrics only. Health responses carry no error detail.
func Handler(r *Registry, token string, health Health) http.Handler {
	mux := healthMux(health)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, req *http.Request) {
		if token != "" {
			got, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
			if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := r.WriteText(w); err != nil {
			// The status is already sent; the scraper sees a truncated body.
			slog.DebugContext(req.Context(), "metrics write", "err", err)
		}
	})
	return mux
}

// HealthHandler serves /healthz and /readyz only. It exposes no counter, so
// it needs no token and may listen on any address, for example for
// Kubernetes probes.
func HealthHandler(health Health) http.Handler { return healthMux(health) }

func healthMux(health Health) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeStatus(w, http.StatusOK, map[string]string{"status": "ok", "version": buildinfo.Version})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, req *http.Request) {
		if health.Ready == nil {
			writeStatus(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		defer cancel()
		if err := health.Ready(ctx); err != nil {
			writeStatus(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
		writeStatus(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	return mux
}

func writeStatus(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // the status is sent; a failed write means the client left
}

// Serve runs the scrape listener until ctx ends. An empty address does
// nothing. It returns an error for an address CheckAddress refuses. The
// listener's goroutines run on wg, so the caller can wait for the server to
// stop before it closes what the handlers use. A listener that fails after it
// started calls fail with the error, which should end the process.
func Serve(ctx context.Context, wg *sync.WaitGroup, fail context.CancelCauseFunc, log *slog.Logger, addr, token string, health Health) error {
	if addr == "" {
		return nil
	}
	if err := CheckAddress(addr, token); err != nil {
		return err
	}
	return listen(ctx, wg, fail, log, "metrics", addr, Handler(Default, token, health), token != "")
}

// ServeHealth runs a listener with /healthz and /readyz only until ctx ends.
// An empty address does nothing. Health responses carry no detail and no
// counter, so a non-loopback address needs no token. wg and fail are as for
// Serve.
func ServeHealth(ctx context.Context, wg *sync.WaitGroup, fail context.CancelCauseFunc, log *slog.Logger, addr string, health Health) error {
	if addr == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return err
	}
	return listen(ctx, wg, fail, log, "health", addr, HealthHandler(health), false)
}

// listen binds addr now, so a port in use fails the caller, then serves until
// ctx ends. Both goroutines run on wg: the server has stopped, and no handler
// is still running, once wg is done. A Serve error after the bind is reported
// through fail rather than only logged, so a process does not keep running
// without its health endpoint.
func listen(ctx context.Context, wg *sync.WaitGroup, fail context.CancelCauseFunc, log *slog.Logger, name, addr string, handler http.Handler, authenticated bool) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("%s listen: %w", name, err)
	}
	log.Info(name+" listening", "addr", ln.Addr().String(), "authenticated", authenticated)
	serveOn(ctx, wg, fail, log, name, ln, handler)
	return nil
}

// serveOn serves handler on ln until ctx ends, with both goroutines on wg.
func serveOn(ctx context.Context, wg *sync.WaitGroup, fail context.CancelCauseFunc, log *slog.Logger, name string, ln net.Listener, handler http.Handler) {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	wg.Go(func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error(name+" serve", "err", err)
			fail(fmt.Errorf("%s serve: %w", name, err))
		}
	})
	wg.Go(func() {
		<-ctx.Done()
		// ctx is already cancelled; shutdown keeps its values but needs its
		// own deadline.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Warn(name+" shutdown", "err", err)
		}
	})
}
