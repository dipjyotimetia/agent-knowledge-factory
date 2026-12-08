package telemetry_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// Pool counters grow by the difference between snapshots, so a cumulative
// pgx count is not added twice, and a pool restart does not go negative.
func TestPoolObserverAddsDeltas(t *testing.T) {
	before := telemetry.DBPoolWaitedAcquires.Value()
	var o telemetry.PoolObserver
	o.Observe(telemetry.PoolSnapshot{Acquired: 3, Idle: 1, Total: 4, Max: 8, WaitedAcquires: 5})
	o.Observe(telemetry.PoolSnapshot{Acquired: 8, Total: 8, Max: 8, WaitedAcquires: 7})
	o.Observe(telemetry.PoolSnapshot{Max: 8, WaitedAcquires: 2})
	if got := telemetry.DBPoolWaitedAcquires.Value() - before; got != 7 {
		t.Fatalf("waited acquires grew by %d, want 7", got)
	}
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `akf_db_pool_connections{state="max"} 8`) {
		t.Fatal("pool max gauge missing")
	}
}

// Retrieval and embedding instruments take only fixed values: a query or a
// workspace passed as a label becomes "other".
func TestRetrievalAndEmbeddingLabelsAreFixed(t *testing.T) {
	telemetry.RetrievalSeconds.Observe(0.01, "lexical", "search", "ok")
	telemetry.RetrievalSeconds.Observe(0.01, "how do I reset a card pin", "search", "ok")
	if telemetry.RetrievalSeconds.Count(telemetry.Other, "search", "ok") == 0 {
		t.Fatal("unknown mode not folded into other")
	}
	telemetry.EmbeddingRequests.Inc("acme-workspace", "ok")
	var out bytes.Buffer
	if err := telemetry.Default.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"reset a card", "acme-workspace"} {
		if strings.Contains(out.String(), leaked) {
			t.Fatalf("%q reached the exposition", leaked)
		}
	}
}

func TestServeHealthNeedsNoTokenAndServesNoCounters(t *testing.T) {
	if err := telemetry.ServeHealth(t.Context(), nil, "", telemetry.Health{}); err != nil {
		t.Fatal(err)
	}
	if err := telemetry.ServeHealth(t.Context(), nil, "no-port", telemetry.Health{}); err == nil {
		t.Fatal("invalid address accepted")
	}
	srv := httptest.NewServer(telemetry.HealthHandler(telemetry.Health{Ready: func(context.Context) error { return nil }}))
	defer srv.Close()
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 200, "/metrics": 404} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s = %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// A port that cannot be bound fails the caller instead of only being logged.
func TestServeHealthReportsBindFailure(t *testing.T) {
	var lc net.ListenConfig
	busy, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	log := slog.New(slog.DiscardHandler)
	if err := telemetry.ServeHealth(t.Context(), log, busy.Addr().String(), telemetry.Health{}); err == nil {
		t.Fatal("a port in use was accepted")
	}
	if err := telemetry.Serve(t.Context(), log, busy.Addr().String(), "", telemetry.Health{}); err == nil {
		t.Fatal("a metrics port in use was accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := telemetry.ServeHealth(ctx, log, "127.0.0.1:0", telemetry.Health{}); err != nil {
		t.Fatalf("a free port was refused: %v", err)
	}
}

func TestSampleRunsImmediatelyAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		telemetry.Sample(ctx, time.Hour, func(context.Context) { calls++; cancel() })
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sample did not stop")
	}
	if calls != 1 {
		t.Fatalf("calls %d", calls)
	}
}
