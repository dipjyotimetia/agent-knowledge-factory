package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeHealthAt(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// An all-interfaces listen address is probed on loopback.
	if err := probeHealthAt(":"+port, time.Second); err != nil {
		t.Fatalf("healthy server: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := probeHealthAt("127.0.0.1:"+port, time.Second); err == nil {
		t.Fatal("unhealthy server passed the probe")
	}
	if err := probeHealthAt("not-an-address", time.Second); err == nil {
		t.Fatal("bad address passed the probe")
	}
}
