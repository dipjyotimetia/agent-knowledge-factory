package jobs_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

func newStore(t *testing.T) (jobs.Store, *postgres.DB) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "jobs-" + uuid.NewString()
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	return jobs.Store{DB: app, Workspace: ws}, app
}

// One lease at a time: a second claim of a held job fails, a claim of a job
// that is not due fails, and only the holder's token may finish it.
func TestClaimIsExclusiveAndFenced(t *testing.T) {
	ctx := t.Context()
	store, _ := newStore(t)
	if err := store.Register(ctx, jobs.KindRetention, time.Hour); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := store.Claim(ctx, jobs.KindRetention, time.Minute)
	if err != nil || !ok {
		t.Fatalf("first claim ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.Claim(ctx, jobs.KindRetention, time.Minute); err != nil || ok {
		t.Fatalf("a held job was claimed twice: ok=%v err=%v", ok, err)
	}
	stranger := jobs.Lease{Kind: jobs.KindRetention, Token: uuid.New()}
	if err := store.Finish(ctx, stranger, nil, time.Minute); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("a stranger finished the job: %v", err)
	}
	if err := store.Extend(ctx, stranger, time.Minute); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("a stranger extended the lease: %v", err)
	}
	if err := store.Extend(ctx, lease, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, lease, nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Claim(ctx, jobs.KindRetention, time.Minute); err != nil || ok {
		t.Fatalf("a job that is not due was claimed: ok=%v err=%v", ok, err)
	}
	list, err := store.List(ctx)
	if err != nil || len(list) != 1 || list[0].LastOutcome != "succeeded" || list[0].Runs != 1 || list[0].Running {
		t.Fatalf("list = %+v err=%v", list, err)
	}
}

// An expired lease, as after a crashed worker, is taken over.
func TestExpiredLeaseIsTakenOver(t *testing.T) {
	ctx := t.Context()
	store, app := newStore(t)
	if err := store.Register(ctx, jobs.KindSources, time.Hour); err != nil {
		t.Fatal(err)
	}
	crashed, ok, err := store.Claim(ctx, jobs.KindSources, time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := app.WithWorkspace(ctx, store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE scheduled_jobs SET lease_until = now() - interval '1 second' WHERE workspace_id = $1`, store.Workspace)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next, ok, err := store.Claim(ctx, jobs.KindSources, time.Minute)
	if err != nil || !ok {
		t.Fatalf("expired lease not taken over: ok=%v err=%v", ok, err)
	}
	if err := store.Finish(ctx, crashed, nil, time.Minute); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("the crashed holder finished after takeover: %v", err)
	}
	if err := store.Finish(ctx, next, errors.New("boom"), time.Minute); err != nil {
		t.Fatal(err)
	}
	list, err := store.List(ctx)
	if err != nil || list[0].LastOutcome != "failed" {
		t.Fatalf("list = %+v err=%v", list, err)
	}
}

// Two runners over one table run a due job once, and a paused job never.
func TestRunnersRunADueJobOnceAndSkipPaused(t *testing.T) {
	ctx := t.Context()
	store, _ := newStore(t)
	var runs, paused atomic.Int32
	job := func() []jobs.Job {
		return []jobs.Job{
			{Kind: jobs.KindCuration, Every: time.Hour, Run: func(context.Context) error { runs.Add(1); return nil }},
			{Kind: jobs.KindDiscovery, Every: time.Hour, Paused: true, Run: func(context.Context) error { paused.Add(1); return nil }},
		}
	}
	a := &jobs.Runner{Store: store, Jobs: job()}
	b := &jobs.Runner{Store: store, Jobs: job()}
	for _, r := range []*jobs.Runner{a, b} {
		if err := r.Register(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a.Tick(ctx)
	b.Tick(ctx)
	if runs.Load() != 1 || paused.Load() != 0 {
		t.Fatalf("runs=%d paused=%d", runs.Load(), paused.Load())
	}
}

// A job that panics is a failed run. It does not end the process or keep
// another job from running.
func TestAPanickingJobFailsAlone(t *testing.T) {
	ctx := t.Context()
	store, _ := newStore(t)
	var ran atomic.Bool
	r := &jobs.Runner{Store: store, Log: slog.New(slog.DiscardHandler), Jobs: []jobs.Job{
		{Kind: jobs.KindSources, Every: time.Hour, Run: func(context.Context) error { panic("bad document") }},
		{Kind: jobs.KindRetention, Every: time.Hour, Run: func(context.Context) error { ran.Store(true); return nil }},
	}}
	if err := r.Register(ctx); err != nil {
		t.Fatal(err)
	}
	r.Tick(ctx)
	status, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	outcome := map[string]string{}
	for _, s := range status {
		outcome[s.Kind] = s.LastOutcome
	}
	if !ran.Load() || outcome[jobs.KindSources] != "failed" || outcome[jobs.KindRetention] != "succeeded" {
		t.Fatalf("ran=%t outcomes %v", ran.Load(), outcome)
	}
}

// When the lease cannot be renewed, the job stops while it still holds it. A
// lock on the row makes the renewal hang, as a stalled database would.
func TestAJobStopsBeforeAnUnrenewedLeaseExpires(t *testing.T) {
	ctx := t.Context()
	store, admin := newStore(t)
	const ttl = 3 * time.Second
	started, release := make(chan time.Time, 1), make(chan struct{})
	var stopped time.Time
	r := &jobs.Runner{Store: store, LeaseTTL: ttl, Log: slog.New(slog.DiscardHandler), Jobs: []jobs.Job{
		{Kind: jobs.KindSources, Every: time.Hour, Run: func(ctx context.Context) error {
			started <- time.Now()
			<-ctx.Done()
			stopped = time.Now()
			close(release)
			return ctx.Err()
		}},
	}}
	if err := r.Register(ctx); err != nil {
		t.Fatal(err)
	}
	locked := make(chan error, 1)
	go func() {
		<-started
		locked <- admin.WithWorkspace(ctx, store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM scheduled_jobs WHERE workspace_id=$1 FOR UPDATE`, store.Workspace); err != nil {
				return err
			}
			select {
			case <-release:
			case <-time.After(2 * ttl):
			}
			return nil
		})
	}()
	before := time.Now()
	r.Tick(ctx)
	if err := <-locked; err != nil {
		t.Fatal(err)
	}
	if held := stopped.Sub(before); stopped.IsZero() || held >= ttl || held < ttl/3 {
		t.Fatalf("the job stopped after %s of a %s lease", held, ttl)
	}
}
