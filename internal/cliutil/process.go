// Package cliutil holds the process lifecycle that factoryd and factory-worker
// share: one context that ends on a signal or on a failure, and a bounded wait
// for the goroutines that run on it.
package cliutil

import (
	"context"
	"errors"
	"log/slog"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// failure marks a context cause that came from Process.Fail, so Err can tell
// it from a signal or a normal stop.
type failure struct{ err error }

func (f failure) Error() string { return f.err.Error() }
func (f failure) Unwrap() error { return f.err }

// Process is the lifetime of one binary. Its context ends on SIGINT or
// SIGTERM, when its parent ends, on Stop, or on Fail. Goroutines that use resources the process
// closes at exit run on Loops, and Join waits for them before those close.
type Process struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	stopSig context.CancelFunc
	Loops   sync.WaitGroup
}

// Start returns a process whose context ends on SIGINT or SIGTERM, or when
// parent ends. main passes context.Background(); a test passes its own.
func Start(parent context.Context) *Process {
	sig, stopSig := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	ctx, cancel := context.WithCancelCause(sig)
	return &Process{ctx: ctx, cancel: cancel, stopSig: stopSig}
}

// Context is the process context.
func (p *Process) Context() context.Context { return p.ctx }

// Fail ends the process context because a part of the process failed after
// startup. Err then returns err. A nil err is a normal stop.
func (p *Process) Fail(err error) {
	if err == nil {
		p.Stop()
		return
	}
	p.cancel(failure{err})
}

// Stop ends the process context without an error and stops listening for
// signals.
func (p *Process) Stop() {
	p.cancel(nil)
	p.stopSig()
}

// Err returns the error passed to Fail, or nil if the process context is
// still live or ended on a signal or Stop.
func (p *Process) Err() error {
	if f, ok := errors.AsType[failure](context.Cause(p.ctx)); ok {
		return f.err
	}
	return nil
}

// Join stops the process and waits for Loops, at most timeout. A goroutine
// that does not stop in time is abandoned and logged, so the process still
// exits. Join may run more than once.
func (p *Process) Join(log *slog.Logger, timeout time.Duration) {
	p.Stop()
	Wait(log, &p.Loops, timeout)
}

// Wait waits for wg, at most timeout.
func Wait(log *slog.Logger, wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Warn("background loops did not stop in time", "timeout", timeout.String())
	}
}
