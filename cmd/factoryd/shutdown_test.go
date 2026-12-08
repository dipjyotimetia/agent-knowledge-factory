package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

// serveHTTP must not return while a handler is still running: main returns
// right after it, and the deferred closes would otherwise cut the request.
func TestServeHTTPWaitsForInFlightRequests(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan struct{})
	var serveErr error
	go func() {
		defer close(returned)
		serveErr = serveHTTP(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), addr, handler, "", "", httpTimeouts{Read: 5 * time.Second, Drain: 5 * time.Second})
	}()

	body := make(chan string, 1)
	go func() {
		var resp *http.Response
		var err error
		for i := 0; i < 100; i++ { // the listener may need a moment
			resp, err = http.Get("http://" + addr + "/")
			if err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			body <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body <- string(raw)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}
	cancel()
	select {
	case <-returned:
		t.Fatal("serveHTTP returned while a request was in flight")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("serveHTTP did not return after the request finished")
	}
	if serveErr != nil {
		t.Fatalf("serveHTTP: %v", serveErr)
	}
	if got := <-body; got != "done" {
		t.Fatalf("in-flight request was cut: %q", got)
	}
}
