package learning_test

import (
	"context"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning/metricstest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// rig is a real PostgreSQL workspace under the non-superuser application role,
// seeded with the synthetic metrics fixture.
type rig struct {
	t     *testing.T
	admin *postgres.DB
	app   *postgres.DB
	ws    string
	fx    metricstest.Fixture
	ids   metricstest.IDs
}

func newRig(t *testing.T, retentionDays int) *rig {
	t.Helper()
	return newRigWith(t, retentionDays, nil)
}

// newRigWith seeds a changed copy of the fixture.
func newRigWith(t *testing.T, retentionDays int, mutate func(*metricstest.Fixture)) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	r := &rig{t: t, admin: admin, app: app, ws: "metrics-" + uuid.NewString(), fx: metricstest.Load(t)}
	if mutate != nil {
		mutate(&r.fx)
	}
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: r.ws, DisplayName: r.ws, RetentionDays: retentionDays}); err != nil {
		t.Fatal(err)
	}
	r.ids = r.fx.Seed(t, admin, app, r.ws)
	return r
}

// exec runs a statement as the installer, for changing stored state the way an
// operator or a publication step would.
func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// normalised is the report as JSON with the workspace name replaced, so two
// workspaces seeded alike can be compared byte for byte.
func normalised(t *testing.T, rep learning.Report) string {
	t.Helper()
	rep.Workspace = "ws"
	raw, err := learning.JSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (r *rig) config() config.Metrics { return r.fx.Config.Metrics() }

func (r *rig) service() *learning.Service {
	svc := learning.New(r.app, r.ws, r.config())
	svc.Now = func() time.Time { return r.fx.Window.AsOf }
	return svc
}

func (r *rig) params(mutate ...func(*learning.Params)) learning.Params {
	p := learning.Params{From: r.fx.Window.From, To: r.fx.Window.To, AsOf: r.fx.Window.AsOf}
	for _, m := range mutate {
		m(&p)
	}
	return p
}

func (r *rig) compute(mutate ...func(*learning.Params)) learning.Report {
	r.t.Helper()
	rep, err := r.service().Compute(context.Background(), r.params(mutate...))
	if err != nil {
		r.t.Fatalf("compute: %v", err)
	}
	return rep
}

// find returns the single row with the id and, for replay, the cohort labels.
func find(t *testing.T, rep learning.Report, id string, cohort map[string]string) learning.Metric {
	t.Helper()
	var found []learning.Metric
	for _, m := range rep.Metrics {
		if m.ID != id {
			continue
		}
		match := true
		for k, v := range cohort {
			if m.Cohort[k] != v {
				match = false
			}
		}
		if match {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("metric %s %v: %d rows", id, cohort, len(found))
	}
	return found[0]
}

func detail(t *testing.T, m learning.Metric, name string) learning.Detail {
	t.Helper()
	for _, d := range m.Details {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("metric %s has no detail %s", m.ID, name)
	return learning.Detail{}
}
