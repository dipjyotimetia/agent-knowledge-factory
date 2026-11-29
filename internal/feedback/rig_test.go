package feedback_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const release = "rel00001"

var base = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.at = c.at.Add(d); c.mu.Unlock() }

const durable = "The daily transfer limit is outdated: it should be 25,000."

type rig struct {
	t     *testing.T
	admin *postgres.DB
	app   *postgres.DB
	ws    string
	clk   *clock
	store feedback.Store
}

func newRig(t *testing.T) *rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "fb-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge", PublishedSHA: release, RetentionDays: 30}); err != nil {
		t.Fatal(err)
	}
	clk := &clock{at: base}
	return &rig{t: t, admin: admin, app: app, ws: ws, clk: clk, store: feedback.Store{DB: app, Clock: clk.now}}
}

func (r *rig) agent(actor string) auth.Principal {
	return auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: actor}
}

func (r *rig) reviewer(actor string) feedback.Reviewer {
	return feedback.Reviewer{WorkspaceID: r.ws, ActorID: actor, Role: auth.RoleReviewer}
}

// submit stores one observation as an agent actor and fails the test on error.
func (r *rig) submit(actor, uri, text string, opts ...func(*feedback.Submission)) feedback.Ack {
	r.t.Helper()
	ack, err := r.submitErr(actor, uri, text, opts...)
	if err != nil {
		r.t.Fatalf("submit: %v", err)
	}
	return ack
}

func (r *rig) submitErr(actor, uri, text string, opts ...func(*feedback.Submission)) (feedback.Ack, error) {
	sub := feedback.Submission{WorkspaceID: r.ws, Principal: r.agent(actor), Channel: feedback.ChannelMCP, KnowledgeURI: uri, Revision: release, Observation: text}
	for _, o := range opts {
		o(&sub)
	}
	return r.store.Submit(context.Background(), sub)
}

func (r *rig) exec(query string, args ...any) {
	r.t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) text(query string, args ...any) string {
	r.t.Helper()
	var s string
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&s)
	}); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// proposal inserts a draft proposal row and returns its ID.
func (r *rig) proposal() string {
	r.t.Helper()
	id := uuid.NewString()
	r.exec(`INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update')`,
		id, r.ws, uuid.NewString())
	return id
}

func (r *rig) relevant(uris []string, runs []string) []feedback.Relevant {
	r.t.Helper()
	got, err := r.store.ListRelevantFeedback(context.Background(), r.ws, "", feedback.Workspace(r.ws), uris, runs, release)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

func ids(in []feedback.Relevant) []string {
	out := make([]string, len(in))
	for i, f := range in {
		out[i] = f.ID
	}
	return out
}

func (r *rig) link(in feedback.LinkInput) feedback.LinkResult {
	r.t.Helper()
	var res feedback.LinkResult
	if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, err = r.store.LinkProposalTx(ctx, tx, r.ws, in)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return res
}

func (r *rig) get(id string) feedback.Record {
	r.t.Helper()
	rec, err := r.store.Get(context.Background(), r.ws, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec
}

type pgxTx = pgx.Tx

func experienceConfig() config.Experience {
	return config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 100000, MaxEventsPerRun: 5000}
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
