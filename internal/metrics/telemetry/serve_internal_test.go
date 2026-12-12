package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
)

// brokenListener fails its first Accept, as a listener does when the socket
// is closed under the server.
type brokenListener struct{ net.Listener }

var errBroken = errors.New("accept: socket closed")

func (brokenListener) Accept() (net.Conn, error) { return nil, errBroken }

// A listener that stops serving after it started ends the process context
// with the cause, instead of only logging it and leaving the process running
// without its health endpoint.
func TestServeFailureEndsTheProcessContext(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	serveOn(ctx, &wg, cancel, slog.New(slog.DiscardHandler), "health", brokenListener{ln}, http.NotFoundHandler())
	<-ctx.Done()
	wg.Wait()
	if cause := context.Cause(ctx); !errors.Is(cause, errBroken) {
		t.Fatalf("cause = %v, want the serve error", cause)
	}
}
