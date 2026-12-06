package telemetry

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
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
			got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = r.WriteText(w)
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
	_ = json.NewEncoder(w).Encode(body)
}

// Serve runs the scrape listener until ctx ends. An empty address does
// nothing. It returns an error for an address CheckAddress refuses.
func Serve(ctx context.Context, log *slog.Logger, addr, token string, health Health) error {
	if addr == "" {
		return nil
	}
	if err := CheckAddress(addr, token); err != nil {
		return err
	}
	listen(ctx, log, "metrics", addr, Handler(Default, token, health), token != "")
	return nil
}

// ServeHealth runs a listener with /healthz and /readyz only until ctx ends.
// An empty address does nothing. Health responses carry no detail and no
// counter, so a non-loopback address needs no token.
func ServeHealth(ctx context.Context, log *slog.Logger, addr string, health Health) error {
	if addr == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return err
	}
	listen(ctx, log, "health", addr, HealthHandler(health), false)
	return nil
}

func listen(ctx context.Context, log *slog.Logger, name, addr string, handler http.Handler, authenticated bool) {
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { // #nosec G118 -- the process context is already cancelled; shutdown needs its own deadline
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	go func() {
		log.Info(name+" listening", "addr", addr, "authenticated", authenticated)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error(name+" listen", "err", err)
		}
	}()
}
