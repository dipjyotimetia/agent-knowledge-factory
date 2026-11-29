package discovery_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// clock is a settable deterministic clock.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = t }

// fakeStarter records investigation starts and can fail on demand.
type fakeStarter struct {
	mu      sync.Mutex
	started []string
	failing bool
}

func (f *fakeStarter) StartInvestigation(_ context.Context, gapID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing {
		return errors.New("queue unavailable")
	}
	f.started = append(f.started, gapID)
	return nil
}

func (f *fakeStarter) set(failing bool) { f.mu.Lock(); f.failing = failing; f.mu.Unlock() }

func (f *fakeStarter) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.started...)
}

type rig struct {
	admin, app *postgres.DB
	ws         string
	exp        *experience.Service
	expClock   *clock
	discClock  *clock
	gaps       *gaps.Service
	starter    *fakeStarter
	svc        *discovery.Service
}

func expConfig() config.Experience {
	return config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 100000, MaxEventsPerRun: 5000}
}

func newRig(t *testing.T, tune ...func(*discovery.Settings)) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "learn-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	r := &rig{admin: admin, app: app, ws: ws, expClock: &clock{at: learningtest.Base.Add(6 * time.Hour)},
		discClock: &clock{at: learningtest.Base.Add(7 * time.Hour)}, starter: &fakeStarter{}}
	r.exp = experience.NewService(app, expConfig())
	r.exp.Clock = r.expClock.now
	r.gaps = gaps.NewService(app)
	r.svc = r.newService(tune...)
	return r
}

// newService builds a fresh discovery service over the same database, as a
// restarted worker would.
func (r *rig) newService(tune ...func(*discovery.Settings)) *discovery.Service {
	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true})
	svc.Gaps, svc.Starter, svc.Clock = r.gaps, r.starter, r.discClock.now
	for _, fn := range tune {
		fn(&svc.Settings)
	}
	return svc
}

func (r *rig) principal(actor string) auth.Principal {
	return auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: actor}
}

// ingest submits every run of a scenario, one batch per run, as the run's actor.
func (r *rig) ingest(t *testing.T, s learningtest.Scenario, prefix string) {
	t.Helper()
	for _, run := range s.Runs {
		r.ingestRun(t, run, prefix)
	}
}

func (r *rig) ingestRun(t *testing.T, run learningtest.Run, prefix string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes(prefix)})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.exp.IngestNative(context.Background(), r.principal(run.Actor), raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, receipt := range res.Receipts {
		if receipt.Status == experience.StatusRejected {
			t.Fatalf("event rejected: %+v", receipt)
		}
	}
}

// drain scans until the stream is exhausted.
func (r *rig) drain(t *testing.T) discovery.ScanResult {
	t.Helper()
	var total discovery.ScanResult
	for range 50 {
		res, err := r.svc.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		total.EventsRead += res.EventsRead
		total.CandidatesCreated += res.CandidatesCreated
		total.BecameEligible += res.BecameEligible
		total.SignalsAttached += res.SignalsAttached
		if !res.More {
			return total
		}
	}
	t.Fatal("scan did not drain")
	return total
}

func (r *rig) dispatch(t *testing.T) discovery.DispatchResult {
	t.Helper()
	res, err := r.svc.Dispatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *rig) list(t *testing.T, f discovery.ListFilter) []discovery.View {
	t.Helper()
	views, err := r.svc.List(context.Background(), f, experience.Cursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	return views
}

// admin runs SQL as the installer for set-up that the runtime role cannot do.
func (r *rig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *rig) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *rig) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&s)
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (r *rig) gapCount(t *testing.T) int {
	return r.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws)
}

func byStatus(views []discovery.View, status learning.Status) []discovery.View {
	var out []discovery.View
	for _, v := range views {
		if v.Status == status {
			out = append(out, v)
		}
	}
	return out
}

func gapDomain(t *testing.T, r *rig, id string) domain.Gap {
	t.Helper()
	gap, err := r.gaps.Status(context.Background(), r.ws, id)
	if err != nil {
		t.Fatal(err)
	}
	return gap
}

type authPrincipal = auth.Principal
type pgxTx = pgx.Tx

func ptr[T any](v T) *T { return &v }

// ingestEnvelopes submits raw envelopes as an actor.
func ingestEnvelopes(t *testing.T, r *rig, actor string, envs []experience.Envelope) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": envs})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.exp.IngestNative(context.Background(), r.principal(actor), raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, receipt := range res.Receipts {
		if receipt.Status == experience.StatusRejected {
			t.Fatalf("event rejected: %+v", receipt)
		}
	}
}
