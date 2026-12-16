// Package jobs runs the worker's periodic batch work (re-embedding, the
// curation drain, retention, learning discovery and source sync) from a
// lease-fenced PostgreSQL table instead of Temporal schedules (ADR 0027).
//
// Each job is one row of scheduled_jobs per workspace and kind. A runner
// claims a due row by writing a fresh lease token, extends the lease while
// the job runs, and finishes it only while it still holds that token. Two
// workers never run the same job at once, and a crashed holder's lease
// expires so another worker takes the job over. Model calls and HTTP I/O in a
// job run here, in a lease-fenced worker loop, never in workflow code.
//
// Each kind polls on its own, so a long source sync does not hold back the
// curation drain or retention behind it.
//
// The lease token fences the claim and the outcome, not the job's own writes.
// If renewal fails for a reason other than a lost lease (a database blip), the
// job keeps running while another worker may claim it once the lease expires,
// so two runs can overlap for up to a third of the lease. Every job body must
// therefore be idempotent, as each workflow's activities were: a new job keeps
// that property or takes its own row lock.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// Kinds of job. The scheduled_jobs CHECK lists the same names.
const (
	KindReembed   = "reembed"
	KindCuration  = "curation"
	KindRetention = "retention"
	KindDiscovery = "discovery"
	KindSources   = "sources"
)

// Job is one periodic piece of work.
type Job struct {
	Kind  string
	Every time.Duration
	// Timeout bounds one run. Zero means DefaultTimeout.
	Timeout time.Duration
	// Paused skips the job while true. AKF_PAUSE_INTAKE pauses the intake
	// jobs (curation, discovery and sources); retention and re-embedding are
	// not intake and keep running.
	Paused bool
	Run    func(context.Context) error
}

// DefaultTimeout bounds a run whose Job sets no Timeout.
const DefaultTimeout = 30 * time.Minute

// Store is the scheduled_jobs table of one workspace.
type Store struct {
	DB        *postgres.DB
	Workspace string
}

// Lease is a claimed run. Token fences every later write.
type Lease struct {
	Kind  string
	Token uuid.UUID
}

// ErrLeaseLost means another worker took the job over, so this run must not
// record its outcome.
var ErrLeaseLost = errors.New("job lease lost")

// Register makes sure a row exists for the job and keeps its interval in step
// with the configuration. A new row is due at once. A changed interval moves
// next_run_at no later than now plus the new interval.
func (s Store) Register(ctx context.Context, kind string, every time.Duration) error {
	secs := max(int(every/time.Second), 1)
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO scheduled_jobs(workspace_id, kind, every_seconds) VALUES ($1, $2, $3)
			ON CONFLICT (workspace_id, kind) DO UPDATE SET every_seconds = excluded.every_seconds,
			    next_run_at = least(scheduled_jobs.next_run_at, now() + make_interval(secs => excluded.every_seconds))
			WHERE scheduled_jobs.every_seconds <> excluded.every_seconds`, s.Workspace, kind, secs)
		return err
	})
}

// Claim takes the job's lease for ttl when the job is due and no live lease
// holds it. ok is false when the job is not due or someone else runs it.
func (s Store) Claim(ctx context.Context, kind string, ttl time.Duration) (Lease, bool, error) {
	token := uuid.New()
	var claimed bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET lease_token = $3,
			    lease_until = clock_timestamp() + make_interval(secs => $4), last_started_at = clock_timestamp()
			WHERE workspace_id = $1 AND kind = $2 AND next_run_at <= clock_timestamp()
			  AND (lease_until IS NULL OR lease_until < clock_timestamp())`,
			s.Workspace, kind, token, ttl.Seconds())
		claimed = err == nil && tag.RowsAffected() == 1
		return err
	})
	if err != nil {
		return Lease{}, false, err
	}
	return Lease{Kind: kind, Token: token}, claimed, nil
}

// Extend renews a held lease. ErrLeaseLost means the token no longer holds it.
func (s Store) Extend(ctx context.Context, l Lease, ttl time.Duration) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET lease_until = clock_timestamp() + make_interval(secs => $4)
			WHERE workspace_id = $1 AND kind = $2 AND lease_token = $3`, s.Workspace, l.Kind, l.Token, ttl.Seconds())
		if err == nil && tag.RowsAffected() != 1 {
			return ErrLeaseLost
		}
		return err
	})
}

// Finish records the outcome, schedules the next run one interval from now
// and releases the lease. A failed run is retried after retry instead, when
// retry is shorter than the interval.
func (s Store) Finish(ctx context.Context, l Lease, runErr error, retry time.Duration) error {
	outcome := "succeeded"
	if runErr != nil {
		outcome = "failed"
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET lease_token = NULL, lease_until = NULL,
			    last_finished_at = clock_timestamp(), last_outcome = $4, runs = runs + 1,
			    next_run_at = clock_timestamp() + make_interval(secs => CASE WHEN $4 = 'failed'
			        THEN least(every_seconds, $5::int) ELSE every_seconds END)
			WHERE workspace_id = $1 AND kind = $2 AND lease_token = $3`,
			s.Workspace, l.Kind, l.Token, outcome, max(int(retry/time.Second), 1))
		if err == nil && tag.RowsAffected() != 1 {
			return ErrLeaseLost
		}
		return err
	})
}

// Status is one job's row, for /readyz detail and the operator.
type Status struct {
	Kind        string
	Every       time.Duration
	NextRunAt   time.Time
	Running     bool
	LastOutcome string
	Runs        int64
}

// List returns every registered job of the workspace.
func (s Store) List(ctx context.Context) ([]Status, error) {
	var out []Status
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT kind, every_seconds, next_run_at, coalesce(lease_until > clock_timestamp(), false),
			    last_outcome, runs FROM scheduled_jobs WHERE workspace_id = $1 ORDER BY kind`, s.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st Status
			var secs int
			if err := rows.Scan(&st.Kind, &secs, &st.NextRunAt, &st.Running, &st.LastOutcome, &st.Runs); err != nil {
				return err
			}
			st.Every = time.Duration(secs) * time.Second
			out = append(out, st)
		}
		return rows.Err()
	})
	return out, err
}

// Runner polls the table and runs each due job. Kinds run independently.
type Runner struct {
	Store Store
	Jobs  []Job
	Log   *slog.Logger
	// Poll is how often the runner looks for a due job. Zero means 15s.
	Poll time.Duration
	// LeaseTTL is how long a claim lasts without renewal. Zero means 2m; the
	// runner renews it every third of that while a job runs.
	LeaseTTL time.Duration
	// Retry is the wait after a failed run, when shorter than the job's
	// interval. Zero means 5m.
	Retry time.Duration
}

// Register writes a row for every job. Run calls it first; the worker may
// call it earlier to fail fast on a database it cannot write.
func (r *Runner) Register(ctx context.Context) error {
	for _, j := range r.Jobs {
		if j.Every <= 0 {
			return fmt.Errorf("job %s: interval must be positive", j.Kind)
		}
		if err := r.Store.Register(ctx, j.Kind, j.Every); err != nil {
			return fmt.Errorf("register job %s: %w", j.Kind, err)
		}
	}
	return nil
}

// Run polls until ctx ends. Each job kind has its own loop, so one slow job
// does not delay the others. A failed poll or job is logged and retried; it
// never stops a loop.
func (r *Runner) Run(ctx context.Context) {
	poll := r.Poll
	if poll <= 0 {
		poll = 15 * time.Second
	}
	ticker := time.NewTicker(poll)
	for {
		err := r.Register(ctx)
		if err == nil {
			break
		}
		r.log().Warn("scheduled jobs registration incomplete", "err", err)
		select {
		case <-ctx.Done():
			ticker.Stop()
			return
		case <-ticker.C:
		}
	}
	ticker.Stop()
	var wg sync.WaitGroup
	for _, j := range r.Jobs {
		wg.Go(func() { r.loop(ctx, j, poll) })
	}
	wg.Wait()
}

// loop runs one job kind whenever it is due, until ctx ends.
func (r *Runner) loop(ctx context.Context, j Job, poll time.Duration) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		r.tickOne(ctx, j)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs every due, unpaused job once, the kinds side by side, and returns
// when all have finished. Tests drive the runner with it; Run uses one loop
// per kind instead (listed in .github/deadcode.allow).
func (r *Runner) Tick(ctx context.Context) {
	var wg sync.WaitGroup
	for _, j := range r.Jobs {
		wg.Go(func() { r.tickOne(ctx, j) })
	}
	wg.Wait()
}

func (r *Runner) tickOne(ctx context.Context, j Job) {
	if ctx.Err() != nil || j.Paused {
		return
	}
	if err := r.runOne(ctx, j); err != nil && !errors.Is(err, context.Canceled) {
		r.log().Warn("scheduled job incomplete", "job", j.Kind, "err", err)
	}
}

func (r *Runner) runOne(ctx context.Context, j Job) error {
	ttl := r.LeaseTTL
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	lease, ok, err := r.Store.Claim(ctx, j.Kind, ttl)
	if err != nil || !ok {
		return err
	}
	timeout := j.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The lease is renewed while the job runs. Losing it cancels the job:
	// someone else holds it now.
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				if err := r.Store.Extend(runCtx, lease, ttl); err != nil {
					if errors.Is(err, ErrLeaseLost) {
						r.log().Warn("scheduled job lease lost", "job", j.Kind)
						cancel()
						return
					}
					r.log().Warn("scheduled job lease renewal incomplete", "job", j.Kind, "err", err)
				}
			}
		}
	}()
	start := time.Now()
	runErr := j.Run(runCtx)
	cancel()
	<-renewed
	if runErr != nil {
		r.log().Warn("scheduled job failed", "job", j.Kind, "err", runErr, "elapsed", time.Since(start))
	} else {
		r.log().Info("scheduled job finished", "job", j.Kind, "elapsed", time.Since(start))
	}
	retry := r.Retry
	if retry <= 0 {
		retry = 5 * time.Minute
	}
	// Record the outcome even when ctx is ending, so a shutdown does not
	// leave the lease to expire.
	finishCtx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelFinish()
	return r.Store.Finish(finishCtx, lease, runErr, retry)
}

func (r *Runner) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}
