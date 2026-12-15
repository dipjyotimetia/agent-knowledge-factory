package harvest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func TestBuildLabelsQueriesByObservedUse(t *testing.T) {
	opt, err := Options{Since: t0.Add(-time.Hour), Until: t0.Add(time.Hour)}.normalize(t0)
	if err != nil {
		t.Fatal(err)
	}
	rows := []row{
		{query: "settlement  cutoff", count: 3, actor: "a1", used: []string{"kb://t/cutoff"}, logged: t0},
		{query: "Settlement cutoff", count: 3, actor: "a2", used: []string{"kb://t/cutoff", "kb://t/batch"}, logged: t0},
		{query: "settlement cutoff", count: 3, actor: "a3", used: []string{"kb://t/cutoff"}, logged: t0},
		{query: "chargeback window", count: 0, actor: "a1", logged: t0},
		{query: "chargeback window", count: 0, actor: "a2", logged: t0},
		{query: "retry policy", count: 2, actor: "a1", logged: t0},
		{query: "card [redacted-card] limit", count: 1, actor: "a1", used: []string{"kb://t/limits"}, logged: t0},
		{query: "[redacted]", count: 0, actor: "a1", logged: t0},
		{query: "email ada@example.com about limits", count: 1, actor: "a1", used: []string{"kb://t/limits"}, logged: t0},
	}
	f := Build(rows, opt)
	if f.Read != len(rows) || f.Withheld != 3 || f.Unsupported != 1 {
		t.Fatalf("counts: %+v", f)
	}
	if len(f.Cases) != 1 {
		t.Fatalf("cases: %+v", f.Cases)
	}
	c := f.Cases[0]
	if c.Query != "settlement cutoff" || c.Kind != evaluations.KindObserved || len(c.Relevant) != 2 || c.Relevant[0] != "kb://t/cutoff" || c.Relevant[1] != "kb://t/batch" {
		t.Fatalf("case: %+v", c)
	}
	if c.Split != evaluations.SplitDev && c.Split != evaluations.SplitHeldOut {
		t.Fatalf("split %q", c.Split)
	}
	// The same query always gets the same id and split.
	again := Build(rows, opt)
	if again.Cases[0].ID != c.ID || again.Cases[0].Split != c.Split {
		t.Fatal("harvest is not deterministic")
	}
	if len(f.Unlabelled) != 1 || f.Unlabelled[0].Query != "chargeback window" || f.Unlabelled[0].Asked != 2 || f.Unlabelled[0].Actors != 2 {
		t.Fatalf("unlabelled: %+v", f.Unlabelled)
	}
	// MinSupport needs that many distinct actors who used a returned item.
	opt.MinSupport = 4
	if got := Build(rows, opt); len(got.Cases) != 0 || got.Unsupported != 2 {
		t.Fatalf("min support: %+v", got)
	}
}

func TestSplitSpreadsCases(t *testing.T) {
	held := 0
	for i := range 300 {
		if split(uuid.NewSHA1(uuid.Nil, []byte{byte(i), byte(i >> 8)}).String(), 3) == evaluations.SplitHeldOut {
			held++
		}
	}
	if held < 60 || held > 140 {
		t.Fatalf("%d of 300 held out at one in three", held)
	}
}

func TestOptionsAreBounded(t *testing.T) {
	for _, o := range []Options{
		{Since: t0, Until: t0},
		{Window: 48 * time.Hour},
		{Limit: MaxLimit + 1},
		{HeldOutEvery: 1},
		{MinSupport: -1},
	} {
		if _, err := o.normalize(t0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", o, err)
		}
	}
}

// Against the database: a query is labelled only by its own actor's use of
// an item the query returned, inside the window, and the harvest writes
// nothing.
func TestHarvestReadsTheQueryLog(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ws := "hv-" + uuid.NewString()
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	logQuery := func(tx pgx.Tx, query, actor string, at time.Time, count int, uris ...string) {
		if _, err := tx.Exec(t.Context(), `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,created_at,operation,actor,item_uris)
			VALUES($1,$2,$3,$4,$5,'search',$6,$7)`, uuid.New(), ws, query, count, at, actor, append([]string{}, uris...)); err != nil {
			t.Fatal(err)
		}
	}
	use := func(tx pgx.Tx, actor, uri string, at time.Time) {
		id := uuid.New()
		if _, err := tx.Exec(t.Context(), `INSERT INTO experience_events(workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,occurred_at,received_at,source,payload_digest,expires_at)
			VALUES($1,$2,$3,$4,'run-1',1,'knowledge.used',0,$5,$5,'native',$6,$5::timestamptz + interval '30 days')`,
			ws, id, actor, "ev-"+id.String(), at, "0000000000000000000000000000000000000000000000000000000000000001"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `INSERT INTO experience_knowledge_links(workspace_id,event_id,ordinal,actor_id,run_id,link_kind,knowledge_uri,release_sha,observed_at)
			VALUES($1,$2,0,$3,'run-1','used',$4,'unknown',$5)`, ws, id, actor, uri, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := admin.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		logQuery(tx, "settlement cutoff", "agent-a", t0, 2, "kb://t/cutoff", "kb://t/batch")
		use(tx, "agent-a", "kb://t/cutoff", t0.Add(5*time.Minute))
		// Used by another actor, or outside the window, or not returned: no label.
		logQuery(tx, "outbox retention", "agent-a", t0, 1, "kb://t/outbox")
		use(tx, "agent-b", "kb://t/outbox", t0.Add(time.Minute))
		use(tx, "agent-a", "kb://t/outbox", t0.Add(2*time.Hour))
		use(tx, "agent-a", "kb://t/limits", t0.Add(time.Minute))
		logQuery(tx, "chargeback window", "agent-b", t0, 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := countRows(t, admin, ws)
	f, err := Harvest(t.Context(), app, ws, Options{Since: t0.Add(-time.Hour), Until: t0.Add(3 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if f.Read != 3 || len(f.Cases) != 1 || f.Cases[0].Query != "settlement cutoff" || len(f.Cases[0].Relevant) != 1 || f.Cases[0].Relevant[0] != "kb://t/cutoff" {
		t.Fatalf("harvest: %+v", f)
	}
	if f.Unsupported != 1 || len(f.Unlabelled) != 1 || f.Workspace != ws {
		t.Fatalf("harvest: %+v", f)
	}
	if after := countRows(t, admin, ws); after != before {
		t.Fatalf("harvest wrote rows: %d -> %d", before, after)
	}
	// Another workspace's log is not read.
	other := "hv-" + uuid.NewString()
	if err := admin.CreateWorkspace(t.Context(), postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	if g, err := Harvest(t.Context(), app, other, Options{Since: t0.Add(-time.Hour), Until: t0.Add(3 * time.Hour)}); err != nil || g.Read != 0 {
		t.Fatalf("another workspace: %+v %v", g, err)
	}
}

func countRows(t *testing.T, db *postgres.DB, ws string) int {
	t.Helper()
	var n int
	if err := db.WithWorkspace(t.Context(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM query_logs WHERE workspace_id=$1) + (SELECT count(*) FROM experience_events WHERE workspace_id=$1)`, ws).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// attach labels a row with each returned item its own actor used inside
// [logged, logged+window) once, and never with an item it did not return.
func TestAttachMatchesActorItemAndWindow(t *testing.T) {
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	logs := []logged{
		{query: "q1", actor: "a", logged: t0, returned: []string{"kb://x", "kb://y", "kb://x"}},
		{query: "q2", actor: "b", logged: t0, returned: []string{"kb://x"}},
	}
	uses := []experience.KnowledgeUse{
		{Actor: "a", URI: "kb://x", At: at(0)},            // at the start: counts
		{Actor: "a", URI: "kb://x", At: at(time.Minute)},  // duplicate use: once
		{Actor: "a", URI: "kb://y", At: at(time.Hour)},    // at the end: excluded
		{Actor: "a", URI: "kb://z", At: at(time.Minute)},  // not returned
		{Actor: "b", URI: "kb://x", At: at(-time.Minute)}, // before the query
	}
	got := attach(logs, uses, time.Hour)
	if len(got) != 2 || !slices.Equal(got[0].used, []string{"kb://x"}) || len(got[1].used) != 0 {
		t.Fatalf("attach: %+v", got)
	}
}
