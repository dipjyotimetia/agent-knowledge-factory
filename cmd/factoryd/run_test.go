package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// envOf is a fake process environment: run reads nothing else.
func envOf(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

// keepDefaultLogger restores the slog default that run replaces.
func keepDefaultLogger(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// A malformed process setting stops factoryd at config load, with the
// message on the stderr run was given, without touching the real environment.
func TestRunRefusesBadProcessSettings(t *testing.T) {
	keepDefaultLogger(t)
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"public metrics address without a token": {
			map[string]string{"AKF_METRICS_ADDR": "0.0.0.0:9090"},
			"a scrape address that is not loopback needs AKF_METRICS_TOKEN",
		},
		"worker stop timeout": {
			map[string]string{"AKF_WORKER_STOP_TIMEOUT": "soon"},
			"AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h",
		},
		"temporal client certificate without its key": {
			map[string]string{"TEMPORAL_TLS_CERT": "/tls/cert.pem"},
			"TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together",
		},
		"retrieval profile with a github credential": {
			map[string]string{"AKF_DEV": "1", "AKF_PROFILE": "retrieval", "GITHUB_APP_ID": "123"},
			"holds no GitHub credential",
		},
		"retrieval profile with temporal": {
			map[string]string{"AKF_DEV": "1", "AKF_PROFILE": "retrieval", "TEMPORAL_ADDRESS": "127.0.0.1:1"},
			"TEMPORAL_ADDRESS is set",
		},
		"factory profile without temporal": {
			map[string]string{"AKF_DEV": "1", "AKF_PROFILE": "factory"},
			"needs TEMPORAL_ADDRESS",
		},
	} {
		var stderr bytes.Buffer
		err := run(t.Context(), nil, envOf(tc.env), &stderr)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if log := stderr.String(); !strings.Contains(log, "msg=config") || !strings.Contains(log, tc.want) {
			t.Fatalf("%s: stderr = %q", name, log)
		}
	}
}

// -healthcheck loads the configuration through the same getenv.
func TestRunHealthcheckUsesGetenv(t *testing.T) {
	var stderr bytes.Buffer
	err := run(t.Context(), []string{"-healthcheck"}, envOf(map[string]string{"AKF_HEALTH_ADDR": "no-port"}), &stderr)
	if err == nil || !strings.HasPrefix(stderr.String(), "healthcheck: AKF_HEALTH_ADDR") {
		t.Fatalf("err = %v, stderr = %q", err, stderr.String())
	}
	stderr.Reset()
	if err := run(t.Context(), []string{"mcp"}, envOf(nil), &stderr); err == nil || !strings.Contains(stderr.String(), "unexpected argument") {
		t.Fatalf("stray argument: %v, %q", err, stderr.String())
	}
	stderr.Reset()
	if err := run(t.Context(), []string{"-version"}, envOf(nil), &stderr); err != nil || strings.Contains(stderr.String(), "msg=") {
		t.Fatalf("-version: %v, %q", err, stderr.String())
	}
	stderr.Reset()
	if err := run(t.Context(), []string{"-no-such-flag"}, envOf(nil), &stderr); err == nil || !strings.Contains(stderr.String(), "no-such-flag") {
		t.Fatalf("unknown flag: %v, %q", err, stderr.String())
	}
}

// run serves until its context ends and then returns without an error: the
// process context derives from the one main passes.
func TestRunStopsWithItsContext(t *testing.T) {
	keepDefaultLogger(t)
	ctx, cancel := context.WithCancel(t.Context())
	var stderr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, nil, envOf(map[string]string{"AKF_DEV": "1", "AKF_HTTP_ADDR": "127.0.0.1:0"}), &stderr)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "listening") {
		if time.Now().After(deadline) {
			t.Fatalf("factoryd did not start: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v; log %s", err, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
}

// syncBuffer is a log sink that run's goroutines and the test may use at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
