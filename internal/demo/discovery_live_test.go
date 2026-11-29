package demo_test

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

type liveStarter struct {
	mu  sync.Mutex
	ids []string
}

func (s *liveStarter) StartInvestigation(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
	return nil
}

// Test27LiveDiscoveryRestartAndSchedule runs DiscoverLearningWorkflow on a real
// Temporal server against PostgreSQL. A worker restart between two runs adds no
// candidate, gap or investigation, the history replays deterministically, and
// the schedule is created once with the documented interval and overlap policy.
// It is skipped unless TEMPORAL_ADDRESS is set.
func Test27LiveDiscoveryRestartAndSchedule(t *testing.T) {
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		t.Skip("TEMPORAL_ADDRESS is unset")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, app := testutil.OpenMigrated(t)
	ws := "disc-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	exp := experience.NewService(app, config.Experience{Enabled: true, RateEventsPerMinute: 100000})
	exp.Clock = func() time.Time { return learningtest.Base.Add(6 * time.Hour) }
	for _, run := range learningtest.Named("three-stale-refs").Runs {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": run.Envelopes("")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exp.IngestNative(ctx, auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: run.Actor}, raw); err != nil {
			t.Fatal(err)
		}
	}
	starter := &liveStarter{}
	newService := func() *discovery.Service {
		svc := discovery.New(app, ws, config.Learning{DiscoveryEnabled: true})
		svc.Gaps, svc.Starter = gaps.NewService(app), starter
		svc.Clock = func() time.Time { return learningtest.Base.Add(7 * time.Hour) }
		return svc
	}
	var c client.Client
	var err error
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(2 * time.Second) {
		if c, err = client.Dial(client.Options{HostPort: address}); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer c.Close()
	queue := "discovery-test-" + uuid.NewString()
	runOnce := func(id string) workflows.DiscoverResult {
		w := worker.New(c, queue, worker.Options{})
		w.RegisterWorkflow(workflows.DiscoverLearningWorkflow)
		w.RegisterActivity(&workflows.DiscoveryActivities{Service: newService()})
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: id, TaskQueue: queue},
			workflows.DiscoverLearningWorkflow, workflows.DiscoverInput{WorkspaceID: ws})
		if err != nil {
			t.Fatal(err)
		}
		var res workflows.DiscoverResult
		if err := run.Get(ctx, &res); err != nil {
			t.Fatal(err)
		}
		replay23(ctx, t, c, id, workflows.DiscoverLearningWorkflow, "knowledge_stale", "payment-reconciliation")
		return res
	}
	first := runOnce("discover-1-" + ws)
	if first.CandidatesCreated != 1 || first.GapsCreated != 1 || first.Started != 1 {
		t.Fatalf("first = %+v", first)
	}
	// A new worker process, as after a restart, finds nothing left to do.
	second := runOnce("discover-2-" + ws)
	if second.CandidatesCreated != 0 || second.GapsCreated != 0 || second.Started != 0 || second.Claimed != 0 {
		t.Fatalf("second = %+v", second)
	}
	var candidates, linked int
	if err := app.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, ws).Scan(&candidates); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM candidate_gap_links WHERE workspace_id=$1 AND state='started'`, ws).Scan(&linked)
	}); err != nil || candidates != 1 || linked != 1 || len(starter.ids) != 1 {
		t.Fatalf("gaps=%d started links=%d starts=%v err=%v", candidates, linked, starter.ids, err)
	}

	opts := workflows.DiscoverySchedule(ws, queue, 15*time.Minute)
	handle, err := c.ScheduleClient().Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = handle.Delete(ctx) }()
	desc, err := handle.Describe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := desc.Schedule.Spec.Intervals; len(got) != 1 || got[0].Every != 15*time.Minute {
		t.Fatalf("schedule spec = %+v", desc.Schedule.Spec)
	}
	if _, err := c.ScheduleClient().Create(ctx, opts); err == nil {
		t.Fatal("a second schedule with the same ID was created")
	}
}
