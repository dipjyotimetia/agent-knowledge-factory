package cliutil

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// Background loops are joined before the database and the Temporal client
// close; a loop that does not stop is abandoned after the timeout.
func TestWait(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var loops sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	stopped := false
	loops.Go(func() {
		<-ctx.Done()
		stopped = true
	})
	cancel()
	Wait(log, &loops, time.Second)
	if !stopped {
		t.Fatal("Wait returned before the loop stopped")
	}
	var stuck sync.WaitGroup
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stuck.Go(func() { <-block })
	start := time.Now()
	Wait(log, &stuck, 20*time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatal("Wait did not time out")
	}
}

// Fail ends the process context and Err reports why; a normal stop is not an
// error.
func TestFailEndsTheProcessWithItsCause(t *testing.T) {
	p := Start(t.Context())
	defer p.Stop()
	if p.Err() != nil {
		t.Fatal("a live process reports an error")
	}
	broken := errors.New("metrics serve: accept failed")
	p.Fail(broken)
	select {
	case <-p.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Fail did not end the process context")
	}
	if !errors.Is(p.Err(), broken) {
		t.Fatalf("Err = %v, want the failure", p.Err())
	}
	p.Fail(errors.New("later"))
	if !errors.Is(p.Err(), broken) {
		t.Fatal("a second failure replaced the first")
	}

	q := Start(t.Context())
	q.Stop()
	<-q.Context().Done()
	if q.Err() != nil {
		t.Fatalf("a normal stop reports %v", q.Err())
	}
}

// Join stops the process and waits for its loops, so a loop on the process
// context has returned when Join does.
func TestJoinStopsAndWaits(t *testing.T) {
	p := Start(t.Context())
	stopped := make(chan struct{})
	p.Loops.Go(func() {
		<-p.Context().Done()
		close(stopped)
	})
	p.Join(slog.New(slog.DiscardHandler), time.Second)
	select {
	case <-stopped:
	default:
		t.Fatal("Join returned before the loop stopped")
	}
	p.Join(slog.New(slog.DiscardHandler), time.Second)
}

// The process context ends with its parent, and that is a normal stop, not
// a failure.
func TestParentEndsTheProcess(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	p := Start(parent)
	defer p.Stop()
	cancel()
	select {
	case <-p.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the parent's end did not end the process context")
	}
	if p.Err() != nil {
		t.Fatalf("a cancelled parent reports %v", p.Err())
	}
}
