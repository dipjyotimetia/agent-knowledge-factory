package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

func noSleep(record *[]time.Duration) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		*record = append(*record, d)
		return ctx.Err()
	}
}

// An unreachable dependency is retried with doubling delays capped at Max,
// instead of the process exiting on the first failure.
func TestStartupRetryBacksOffUntilSuccess(t *testing.T) {
	var slept []time.Duration
	r := startupRetry{Initial: time.Second, Max: 4 * time.Second, sleep: noSleep(&slept)}
	calls := 0
	before := telemetry.StartupRetries.Value("temporal")
	err := r.do(context.Background(), slog.New(slog.DiscardHandler), "temporal", func(context.Context) error {
		calls++
		if calls < 5 {
			return errors.New("connection refused")
		}
		return nil
	}, nil)
	if err != nil || calls != 5 {
		t.Fatalf("err %v calls %d", err, calls)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}
	if fmt.Sprint(slept) != fmt.Sprint(want) {
		t.Fatalf("delays %v, want %v", slept, want)
	}
	if got := telemetry.StartupRetries.Value("temporal") - before; got != 4 {
		t.Fatalf("retries counted %d", got)
	}
}

// Invalid configuration is not retried: a forge configuration error stops
// startup at once.
func TestStartupRetryStopsOnPermanentError(t *testing.T) {
	var slept []time.Duration
	r := startupRetry{sleep: noSleep(&slept)}
	calls := 0
	err := r.do(context.Background(), slog.New(slog.DiscardHandler), "forge", func(context.Context) error {
		calls++
		return verifyForge(context.Background(), slog.New(slog.DiscardHandler), nil, func(string) string { return "" }, false)
	}, func(err error) bool { return errors.Is(err, errForgeConfig) })
	if !errors.Is(err, errForgeConfig) || calls != 1 || len(slept) != 0 {
		t.Fatalf("err %v calls %d slept %v", err, calls, slept)
	}
}

func TestStartupRetryHonoursLimitAndShutdown(t *testing.T) {
	var slept []time.Duration
	r := startupRetry{Initial: time.Second, Max: time.Second, Limit: 500 * time.Millisecond, sleep: noSleep(&slept)}
	if err := r.do(context.Background(), slog.New(slog.DiscardHandler), "database", func(context.Context) error { return errors.New("down") }, nil); err == nil {
		t.Fatal("limit not applied")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = startupRetry{sleep: noSleep(&slept)}
	if err := r.do(ctx, slog.New(slog.DiscardHandler), "database", func(context.Context) error { return errors.New("down") }, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown not honoured: %v", err)
	}
	if _, err := startupRetryFromEnv(func(string) string { return "soon" }); err == nil {
		t.Fatal("invalid AKF_STARTUP_RETRY_TIMEOUT accepted")
	}
	got, err := startupRetryFromEnv(func(string) string { return "10m" })
	if err != nil || got.Limit != 10*time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
}

// /readyz reports not ready while the worker is starting and follows the
// dependency check afterwards. /healthz stays 200 so a liveness probe does not
// restart a worker that is waiting for a dependency.
func TestReadinessGatesUntilStarted(t *testing.T) {
	gate := &readiness{}
	srv := httptest.NewServer(telemetry.HealthHandler(telemetry.Health{Ready: gate.Ready}))
	defer srv.Close()
	status := func(path string) int {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status("/readyz") != http.StatusServiceUnavailable || status("/healthz") != http.StatusOK {
		t.Fatal("starting worker must be live and not ready")
	}
	if status("/metrics") != http.StatusNotFound {
		t.Fatal("health listener must not serve counters")
	}
	var healthy atomic.Bool
	healthy.Store(true)
	gate.set(func(context.Context) error {
		if healthy.Load() {
			return nil
		}
		return errors.New("down")
	})
	if status("/readyz") != http.StatusOK {
		t.Fatal("started worker not ready")
	}
	healthy.Store(false)
	if status("/readyz") != http.StatusServiceUnavailable {
		t.Fatal("dependency failure not reported")
	}
}
