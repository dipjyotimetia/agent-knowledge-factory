package demo_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/jobs"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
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

// Test27DiscoveryJobRestartAddsNothing runs the discovery job against
// PostgreSQL twice, each time with a new service as after a worker restart.
// The second pass adds no candidate, gap or investigation.
func Test27DiscoveryJobRestartAddsNothing(t *testing.T) {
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
	runOnce := func(string) jobs.DiscoveryResult {
		res, err := jobs.Discovery{Service: newService()}.Pass(ctx)
		if err != nil {
			t.Fatal(err)
		}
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

}
