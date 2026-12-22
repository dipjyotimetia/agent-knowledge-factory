package cliutil

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A loop that panics is started again, does not disturb another loop, and
// makes the process not ready only while it keeps failing.
func TestSupervisorRestartsAPanickingLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	var clock atomic.Int64
	var delays []time.Duration
	var log bytes.Buffer
	s := &Supervisor{Log: slog.New(slog.NewTextHandler(&log, nil)), Loops: &wg,
		now: func() time.Time { return time.Unix(clock.Load(), 0) },
	}
	s.sleep = func(_ context.Context, d time.Duration) {
		delays = append(delays, d)
		if len(delays) == failingAfter && !errors.Is(s.Ready(ctx), ErrLoopFailing) {
			t.Errorf("ready after %d panics in a row", len(delays))
		}
	}
	healthy, recovered := make(chan struct{}), make(chan struct{})
	s.Go(ctx, "publication", func(ctx context.Context) {
		close(healthy)
		<-ctx.Done()
	})
	runs := 0
	s.Go(ctx, "jobs", func(ctx context.Context) {
		if runs++; runs <= failingAfter {
			panic("a value that quotes a source document")
		}
		close(recovered)
		<-ctx.Done()
	})
	<-healthy
	select {
	case <-recovered:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop was not started again")
	}
	if len(delays) != failingAfter || delays[0] != restartInitial || delays[2] != 4*restartInitial {
		t.Fatalf("delays %v", delays)
	}
	clock.Add(int64(restartStable / time.Second))
	if err := s.Ready(ctx); err != nil {
		t.Fatalf("not ready after a stable run: %v", err)
	}
	cancel()
	wg.Wait()
	if out := log.String(); strings.Contains(out, "source document") || !strings.Contains(out, "stack=") {
		t.Fatalf("log %s", out)
	}
}

func TestGuardNamesARuntimeError(t *testing.T) {
	var log bytes.Buffer
	var m map[string]int
	err := Guard("job-sources", slog.New(slog.NewTextHandler(&log, nil)), func() error { m["x"] = 1; return nil })
	if !errors.Is(err, ErrPanicked) || !strings.Contains(log.String(), "assignment to entry in nil map") {
		t.Fatalf("%v: %s", err, log.String())
	}
	broken := errors.New("broken")
	if err := Guard("job-sources", nil, func() error { return broken }); !errors.Is(err, broken) {
		t.Fatalf("err = %v", err)
	}
}
