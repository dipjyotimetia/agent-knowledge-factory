package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// errForgeConfig marks a forge check that failed because of the process
// configuration. Retrying cannot fix it, so the worker exits.
var errForgeConfig = errors.New("forge configuration")

// errStarting is the readiness error while the worker is still starting.
var errStarting = errors.New("starting")

// startupRetry retries a dependency that is not reachable yet with bounded
// exponential backoff. Limit is the total time allowed; zero retries until
// the process is stopped.
type startupRetry struct {
	Initial, Max, Limit time.Duration
	// sleep is replaced in tests.
	sleep func(context.Context, time.Duration) error
}

func startupRetryFromEnv(getenv func(string) string) (startupRetry, error) {
	r := startupRetry{Initial: time.Second, Max: time.Minute}
	if raw := getenv("AKF_STARTUP_RETRY_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return startupRetry{}, errors.New("AKF_STARTUP_RETRY_TIMEOUT must be a duration of 0 or more")
		}
		r.Limit = d
	}
	return r, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// do calls fn until it succeeds. It stops early when ctx ends, when the limit
// passes, or when permanent reports the error cannot be fixed by waiting.
// Each failure is logged and counted under dependency.
func (r startupRetry) do(ctx context.Context, log *slog.Logger, dependency string, fn func(context.Context) error, permanent func(error) bool) error {
	sleep := r.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	initial, maxDelay := r.Initial, r.Max
	if initial <= 0 {
		initial = time.Second
	}
	if maxDelay < initial {
		maxDelay = initial
	}
	start := time.Now()
	delay := initial
	for attempt := 1; ; attempt++ {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if permanent != nil && permanent(err) {
			return err
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		telemetry.StartupRetries.Inc(dependency)
		if r.Limit > 0 && time.Since(start)+delay > r.Limit {
			return fmt.Errorf("%s unreachable after %d attempts: %w", dependency, attempt, err)
		}
		log.Warn("dependency not ready; retrying", "dependency", dependency, "attempt", attempt, "retry_in", delay.String(), "err", err)
		if err := sleep(ctx, delay); err != nil {
			return errors.Join(fmt.Errorf("%s not reached before shutdown", dependency), err)
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// readiness is the worker's /readyz. It reports not ready until the worker
// has reached every dependency and started polling, and then checks the
// database and Temporal on each probe.
type readiness struct {
	check atomic.Pointer[func(context.Context) error]
}

func (r *readiness) Ready(ctx context.Context) error {
	fn := r.check.Load()
	if fn == nil {
		return errStarting
	}
	return (*fn)(ctx)
}

func (r *readiness) set(fn func(context.Context) error) {
	r.check.Store(&fn)
	telemetry.ProcessReady.Set(1)
}
