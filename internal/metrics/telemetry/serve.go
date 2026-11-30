package telemetry

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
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

// Handler serves the registry at /metrics. With a token it requires the
// bearer. It serves nothing else, so a scrape port exposes no other route.
func Handler(r *Registry, token string) http.Handler {
	mux := http.NewServeMux()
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

// Serve runs the scrape listener until ctx ends. An empty address does
// nothing. It returns an error for an address CheckAddress refuses.
func Serve(ctx context.Context, log *slog.Logger, addr, token string) error {
	if addr == "" {
		return nil
	}
	if err := CheckAddress(addr, token); err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: Handler(Default, token), ReadHeaderTimeout: 5 * time.Second}
	go func() { // #nosec G118 -- the process context is already cancelled; shutdown needs its own deadline
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	go func() {
		log.Info("metrics listening", "addr", addr, "authenticated", token != "")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics listen", "err", err)
		}
	}()
	return nil
}
