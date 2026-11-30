package procedure_test

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// tools is the allowlist of the fixtures. verify_schema has an alias, so two
// runs may report the same tool under two names.
func tools() []config.ProcedureTool {
	return []config.ProcedureTool{
		{Name: "validate_event_schema", Aliases: []string{"avro-validate", "schema.check"}, Purpose: "validate-schema", ParamSchema: "movement-event-v1"},
		{Name: "check_dedupe_key", Purpose: "check-dedupe", ParamSchema: "movement-event-v1"},
		{Name: "run_tests", Aliases: []string{"go_test", "pytest"}, Purpose: "run-suite", ParamSchema: "suite-ref"},
		{Name: "lint_events", Purpose: "lint", ParamSchema: "movement-event-v1"},
	}
}

func learningConfig() config.Learning {
	return config.Learning{DiscoveryEnabled: true, ProcedureMiningEnabled: true, ProcedureTools: tools()}
}

const (
	entity  = "kb://banking/events/movement-lifecycle"
	release = learningtest.Revision
)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = t }

type fakeStarter struct {
	mu      sync.Mutex
	started []string
}

func (f *fakeStarter) StartInvestigation(_ context.Context, gapID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, gapID)
	return nil
}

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
	store      procedure.Store
}

func newRig(t *testing.T, tune ...func(*config.Learning)) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "proc-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	r := &rig{admin: admin, app: app, ws: ws, expClock: &clock{at: learningtest.Base.Add(6 * time.Hour)},
		discClock: &clock{at: learningtest.Base.Add(7 * time.Hour)}, starter: &fakeStarter{}}
	r.exp = experience.NewService(app, config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 100000, MaxEventsPerRun: 5000})
	r.exp.Clock = r.expClock.now
	r.gaps = gaps.NewService(app)
	r.svc = r.newService(tune...)
	r.store = procedure.Store{DB: app, Workspace: ws}
	return r
}

// newService builds a fresh service over the same database, as a restarted
// worker would.
func (r *rig) newService(tune ...func(*config.Learning)) *discovery.Service {
	cfg := learningConfig()
	for _, fn := range tune {
		fn(&cfg)
	}
	svc := discovery.New(r.app, r.ws, cfg)
	svc.Gaps, svc.Starter, svc.Clock = r.gaps, r.starter, r.discClock.now
	procedure.Enable(svc, cfg)
	return svc
}

func (r *rig) principal(actor string) auth.Principal {
	return auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: actor}
}

func (r *rig) ingest(t *testing.T, runs ...learningtest.Run) {
	t.Helper()
	for _, run := range runs {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes(r.ws + "-")})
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
}

func (r *rig) drain(t *testing.T) {
	t.Helper()
	for range 50 {
		res, err := r.svc.Scan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !res.More {
			return
		}
	}
	t.Fatal("scan did not drain")
}

func (r *rig) dispatch(t *testing.T) discovery.DispatchResult {
	t.Helper()
	res, err := r.svc.Dispatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (r *rig) list(t *testing.T) []discovery.View {
	t.Helper()
	views, err := r.svc.List(context.Background(), discovery.ListFilter{Kind: learning.KindProcedureOpportunity}, experience.Cursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	return views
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

func steps(names ...string) []learningtest.Step {
	out := make([]learningtest.Step, len(names))
	for i, n := range names {
		out[i] = learningtest.Step{Tool: n}
	}
	return out
}

// verified is a run that passed an independent check after the standard
// two-tool pattern.
func verified(id, actor string, minute int, tool ...string) learningtest.Run {
	if len(tool) == 0 {
		tool = []string{"validate_event_schema", "check_dedupe_key"}
	}
	return learningtest.Run{ID: id, Actor: actor, Task: "event-verification", OffsetMinutes: minute, Used: []string{entity},
		Steps: steps(tool...), Outcome: "success", Check: "success"}
}

func configTool(name string) config.ProcedureTool {
	return config.ProcedureTool{Name: name, Purpose: "p", ParamSchema: "s"}
}

func regexpMust(pattern string) *regexp.Regexp { return regexp.MustCompile(pattern) }
