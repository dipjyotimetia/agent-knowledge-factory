package cliutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// Restart delays and limits of a supervised loop.
const (
	restartInitial = time.Second
	restartMax     = time.Minute
	// restartStable is how long a restarted loop has to run before its
	// earlier panics are forgotten.
	restartStable = 5 * time.Minute
	// failingAfter is how many panics in a row make the process not ready.
	failingAfter = 3
)

// ErrLoopFailing is the readiness error while a loop keeps panicking.
var ErrLoopFailing = errors.New("a background loop keeps failing")

// Supervisor runs the long-lived loops of a process. A loop that panics is
// logged, counted and started again after a delay, so a fault in one of them
// does not stop the others, which would end publication for every reader
// because one source document broke a parser.
type Supervisor struct {
	Log   *slog.Logger
	Loops *sync.WaitGroup
	// sleep and now are replaced in tests.
	sleep func(context.Context, time.Duration)
	now   func() time.Time

	mu      sync.Mutex
	panics  map[string]int
	started map[string]time.Time
}

// Go runs loop until ctx ends or loop returns. name must be one of
// the telemetry.Loop constants.
func (s *Supervisor) Go(ctx context.Context, name string, loop func(context.Context)) {
	s.Loops.Go(func() {
		delay := restartInitial
		for {
			s.note(name, false)
			if err := Guard(name, s.Log, func() error { loop(ctx); return nil }); err == nil || ctx.Err() != nil {
				return
			}
			if s.note(name, true) == 1 {
				delay = restartInitial
			}
			s.wait(ctx, delay)
			if ctx.Err() != nil {
				return
			}
			delay = min(delay*2, restartMax)
		}
	})
}

// note records a start or a panic and returns the panics in a row.
func (s *Supervisor) note(name string, panicked bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.panics == nil {
		s.panics, s.started = map[string]int{}, map[string]time.Time{}
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	if !panicked {
		s.started[name] = now()
		return s.panics[name]
	}
	if now().Sub(s.started[name]) >= restartStable {
		s.panics[name] = 0
	}
	s.panics[name]++
	return s.panics[name]
}

func (s *Supervisor) wait(ctx context.Context, d time.Duration) {
	if s.sleep != nil {
		s.sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Ready reports ErrLoopFailing while a loop has panicked several times in a
// row and has not run for a while since. The response carries no detail; the
// log and the metric name the loop.
func (s *Supervisor) Ready(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	for name, n := range s.panics {
		if n >= failingAfter && now().Sub(s.started[name]) < restartStable {
			return ErrLoopFailing
		}
	}
	return nil
}

// ErrPanicked is the error of work that Guard stopped.
var ErrPanicked = errors.New("panicked")

// Guard runs fn and turns a panic into ErrPanicked. The panic is counted under
// name and logged with its stack. A panic value can quote the document that
// caused it, so only a Go runtime error is written out; for any other value the
// log has its type.
func Guard(name string, log *slog.Logger, fn func() error) (err error) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		detail := fmt.Sprintf("%T", v)
		if re, ok := errors.AsType[runtime.Error](asError(v)); ok {
			detail = re.Error()
		}
		telemetry.LoopPanics.Inc(name)
		if log == nil {
			log = slog.Default()
		}
		log.Error("background work panicked", "loop", name, "panic", detail, "stack", string(debug.Stack()))
		err = fmt.Errorf("%s %w", name, ErrPanicked)
	}()
	return fn()
}

func asError(v any) error {
	err, _ := v.(error)
	return err
}
