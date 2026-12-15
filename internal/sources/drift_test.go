package sources_test

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type recordingStarter struct {
	mu      sync.Mutex
	started []string
}

func (s *recordingStarter) StartInvestigation(_ context.Context, gapID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, gapID)
	return nil
}

// release installs a synthetic active release whose items cite the given
// resources, with links built by the production code. The release rows are
// written by the installer connection because publication, not this package,
// owns them.
func (r *rig) release(items map[string][]string) string {
	r.t.Helper()
	return r.releaseWithBodies(items, nil)
}

// releaseWithBodies is release with an item body per URI ("b" when absent).
func (r *rig) releaseWithBodies(items map[string][]string, bodies map[string]string) string {
	r.t.Helper()
	ctx := context.Background()
	release, receipt, key := uuid.NewString(), uuid.NewString(), sha(0x5e1)
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
				VALUES($1,$2,1,'',0,$3,'tree','policy','dataset','eval','passed','validated','{}')`, []any{r.ws, receipt, key}},
			{`INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id) VALUES($1,$2,'o/r',$3,'tree','policy','dataset',$4)`,
				[]any{r.ws, release, key, receipt}},
			{`UPDATE workspaces SET active_release_id=$2, active_publication_receipt_id=$3, published_sha=$4, publication_hold=false WHERE id=$1`, []any{r.ws, release, receipt, key}},
		} {
			if _, err := tx.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				return err
			}
		}
		for uri, resources := range items {
			raw, err := json.Marshal(map[string]any{"sources": append([]string{}, resources...)})
			if err != nil {
				return err
			}
			meta := string(raw)
			body := "b"
			if b, ok := bodies[uri]; ok {
				body = b
			}
			if _, err := tx.Exec(ctx, `INSERT INTO knowledge_items(id,workspace_id,uri,item_type,title,body,git_sha,path,status,trust_tier,metadata,approved)
				VALUES($1,$2,$3,'concept','t',$7,$4,$6,'stable','verified',$5::jsonb,true)`, uuid.NewString(), r.ws, uri, key, meta, path.Base(uri)+".md", body); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		res, err := sources.BuildLinksTx(ctx, tx, r.ws, release, key, sources.ManifestComplete)
		if err != nil || !res.Complete {
			r.t.Fatalf("links: %+v %v", res, err)
		}
		return nil
	})
	return release
}

// 31-G: a tracked synthetic fixture produces exactly one drift candidate, with
// old and new digests, through the shared candidate machinery. No live
// provider is involved.
func Test31GTrackedFixtureProducesOneDriftCandidate(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(0xa1), sha(0xb2)
	f.commit(a, map[string]string{"docs/a.md": "alpha v1\n", "docs/b.md": "beta\n"})
	f.commit(b, map[string]string{"docs/a.md": "alpha v2\n", "docs/c.md": "gamma\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	// One approved item cites a.md at A. Nothing cites b.md.
	r.release(map[string][]string{"kb://synthetic/a": {"https://github.com/acme/docs/blob/" + a + "/docs/a.md"}})
	if links, err := r.store().LinksFor(t.Context(), r.activeRelease(), ""); err != nil || len(links) != 1 || links[0].SourceID != "kb" || links[0].Location != loc+"docs/a.md" {
		t.Fatalf("links: %+v %v", links, err)
	}

	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true})
	svc.Clock = r.clock
	// Nothing has changed since the release, and first sight is not drift.
	if res, err := svc.ScanDrift(t.Context()); err != nil || res.CandidatesCreated != 0 {
		t.Fatalf("initial scan: %+v %v", res, err)
	}
	f.point("main", b)
	if res := mustSync(t, s, "kb"); res.Outcome != "complete" {
		t.Fatalf("sync: %+v", res)
	}
	res, err := svc.ScanDrift(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.CandidatesCreated != 1 || res.BecameEligible != 1 || res.Unlinked < 1 {
		t.Fatalf("drift scan: %+v", res)
	}
	again, err := svc.ScanDrift(t.Context())
	if err != nil || again.ChangesRead != 0 || again.CandidatesCreated != 0 {
		t.Fatalf("a repeat scan must be a no-op: %+v %v", again, err)
	}
	list, err := svc.List(t.Context(), discovery.ListFilter{Kind: learning.KindDrift}, experience.Cursor{}, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("drift candidates: %+v %v", list, err)
	}
	c := list[0]
	if c.Status != learning.StatusEligible || c.Entity != "kb://synthetic/a" || c.FailureClass != learning.ReasonSourceChanged || c.Scope != discovery.DriftTask {
		t.Fatalf("candidate: %+v", c.Candidate)
	}
	detail, err := svc.Get(t.Context(), c.ID)
	if err != nil || len(detail.Drift) != 1 {
		t.Fatalf("detail: %+v %v", detail, err)
	}
	d := detail.Drift[0]
	if d.OldVersion != a || d.NewVersion != b || d.OldDigest == "" || d.NewDigest == "" || d.OldDigest == d.NewDigest || d.Location != loc+"docs/a.md" {
		t.Fatalf("drift detail: %+v", d)
	}
	// Content is never copied into the candidate.
	for _, table := range []string{"learning_candidates", "candidate_signals", "learning_candidate_drift"} {
		if n := r.count(`SELECT count(*) FROM ` + table + ` t WHERE workspace_id=$1 AND (t::text LIKE '%alpha v1%' OR t::text LIKE '%alpha v2%')`); n != 0 {
			t.Fatalf("%s holds source content", table)
		}
	}
	// It is a hypothesis: by default no gap is created and nothing is rewritten.
	starter := &recordingStarter{}
	svc.Gaps, svc.Starter = gaps.NewService(r.app), starter
	disp, err := svc.Dispatch(t.Context())
	if err != nil || disp.Claimed != 0 || len(starter.started) != 0 {
		t.Fatalf("a drift candidate acted on its own: %+v %v", disp, err)
	}
}

// 31-G: with drift_creates_gap on, the same candidate takes the existing
// candidate-to-gap outbox. There is no second path.
func Test31GDriftCandidateUsesTheSharedGapOutbox(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(0xa1), sha(0xb2)
	f.commit(a, map[string]string{"docs/a.md": "alpha v1\n"})
	f.commit(b, map[string]string{"docs/a.md": "alpha v2\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	r.release(map[string][]string{"kb://synthetic/a": {"github://acme/docs/docs/a.md"}})
	f.point("main", b)
	mustSync(t, s, "kb")

	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true, DriftCreatesGap: true})
	svc.Clock = r.clock
	starter := &recordingStarter{}
	svc.Gaps, svc.Starter = gaps.NewService(r.app), starter
	if res, err := svc.ScanDrift(t.Context()); err != nil || res.CandidatesCreated != 1 {
		t.Fatalf("scan: %+v %v", res, err)
	}
	disp, err := svc.Dispatch(t.Context())
	if err != nil || disp.Claimed != 1 || disp.Created != 1 || disp.Started != 1 || len(starter.started) != 1 {
		t.Fatalf("dispatch: %+v %v", disp, err)
	}
	if n := r.count(`SELECT count(*) FROM candidate_gap_links l JOIN learning_candidates c ON (c.workspace_id,c.id)=(l.workspace_id,l.candidate_id)
		WHERE l.workspace_id=$1 AND c.kind='drift' AND l.state='started'`); n != 1 {
		t.Fatalf("outbox rows = %d", n)
	}
	var summary string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT summary FROM gap_reports WHERE workspace_id=$1`, r.ws).Scan(&summary)
	})
	if summary == "" || (len(summary) > 0 && (contains(summary, "alpha v") || contains(summary, "github://"))) {
		t.Fatalf("gap summary %q must be a labelled hypothesis without content", summary)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func (r *rig) activeRelease() string {
	r.t.Helper()
	var id string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT active_release_id::text FROM workspaces WHERE id=$1`, r.ws).Scan(&id)
	})
	return id
}

// 31-G: the existing pinned banking source still works. Its example
// configuration loads, it syncs to the pinned commit only, and a moved branch
// changes nothing.
func Test31GPinnedBankingSourceStillWorks(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "examples", "banking", "config.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0].SourceMode() != "pinned" || !cfg.Sources[0].WorkspaceShareable {
		t.Fatalf("banking sources: %+v", cfg.Sources)
	}
	readme, err := os.ReadFile(filepath.Join("..", "ingestion", "github", "testdata", "readme.md"))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile(filepath.Join("..", "ingestion", "github", "testdata", "movement-lifecycle-event.avsc"))
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	f := newFakeGitHub(t)
	f.owner, f.repo = "dipjyotimetia", "distributed-systems"
	pin := cfg.Sources[0].PinSHA
	f.commit(pin, map[string]string{"contracts/avro/README.md": string(readme), "contracts/avro/movement-lifecycle-event.avsc": string(schema)})
	f.point("main", pin)
	src := cfg.Sources[0]
	src.BaseURL, src.AllowHosts = f.srv.URL, []string{f.host()}
	s := r.syncer([]config.Source{src})
	s.Lookup = func(string) string { return "banking-test-token" }
	res := mustSync(t, s, "distributed-systems")
	if res.Outcome != "complete" || res.Snapshots != 2 {
		t.Fatalf("banking sync: %+v", res)
	}
	for _, sn := range r.snapshots("") {
		if sn.Revision != pin || sn.SourceID != "distributed-systems" || sn.Provider != "github" || sn.Identity != "proven" {
			t.Fatalf("snapshot: %+v", sn)
		}
	}
	// The pinned source is classified by operator configuration, not by text.
	var class string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT classification FROM source_snapshots WHERE workspace_id=$1 AND location LIKE '%README.md'`, r.ws).Scan(&class)
	})
	if class != "contract" {
		t.Fatalf("classification = %q", class)
	}
	again := mustSync(t, s, "distributed-systems")
	if again.Changes != 0 || again.Snapshots != 0 {
		t.Fatalf("a pinned source changed on a repeat sync: %+v", again)
	}
	if d, err := (sources.Access{DB: r.app, Workspace: r.ws}).Decide(t.Context(), sources.Ref{SourceID: "distributed-systems", Location: res2loc}); err != nil || !d.Allowed {
		t.Fatalf("decision: %+v %v", d, err)
	}
}

const res2loc = "github://dipjyotimetia/distributed-systems/contracts/avro/README.md"

// 31-E: the curator's view of the pinned tree leaves out items whose source is
// no longer shareable.
func Test31EWithdrawnItemsAreHiddenFromTheCurator(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n", "docs/b.md": "beta\n"})
	f.point("main", sha(1))
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	release := r.release(map[string][]string{
		"kb://synthetic/a": {"github://acme/docs/docs/a.md"},
		"kb://synthetic/b": {"github://acme/docs/docs/b.md"},
		"kb://synthetic/c": {},
	})
	store := investigation.Store{DB: r.app, Workspace: r.ws}
	if got, err := store.WithdrawnPaths(t.Context(), release); err != nil || len(got) != 0 {
		t.Fatalf("before: %v %v", got, err)
	}
	if _, err := r.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "kb", Location: loc + "docs/a.md", Kind: sources.KindPermissionChange,
		Reason: "object-permission-change", Actor: "ops", Purge: true}); err != nil {
		t.Fatal(err)
	}
	got, err := store.WithdrawnPaths(t.Context(), release)
	if err != nil || len(got) != 1 || got[0] != "a.md" {
		t.Fatalf("after the object was revoked: %v %v", got, err)
	}
}

// With learning.drift_relevance on, a change of a cited file makes a drift
// candidate only for the items its changed lines bear on. An unrelated edit
// and a format-only edit are counted and make none. With it off, every item
// that cites the file is a candidate, as before.
func TestDriftRelevanceSkipsUnrelatedEdits(t *testing.T) {
	a, b := sha(0xa1), sha(0xb2)
	v1 := "retention_days: 14\nfooter_note: maintained by the platform guild\n"
	v2 := "retention_days: 14\nfooter_note: maintained by the reliability guild\n"
	v3 := "retention_days: 30\nfooter_note: maintained by the reliability guild\n"
	run := func(t *testing.T, relevance bool) (first, second discovery.DriftResult) {
		r := newRig(t)
		f := newFakeGitHub(t)
		c := sha(0xc3)
		f.commit(a, map[string]string{"docs/cfg.yaml": v1})
		f.commit(b, map[string]string{"docs/cfg.yaml": v2})
		f.commit(c, map[string]string{"docs/cfg.yaml": v3})
		f.point("main", a)
		s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
		mustSync(t, s, "kb")
		res := "https://github.com/acme/docs/blob/" + a + "/docs/cfg.yaml"
		r.releaseWithBodies(map[string][]string{"kb://synthetic/retention": {res}, "kb://synthetic/owners": {res}},
			map[string]string{
				"kb://synthetic/retention": "Outbox rows are kept for retention_days days.",
				"kb://synthetic/owners":    "The guild that maintains the reliability tooling owns this file.",
			})
		svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true, DriftRelevance: relevance})
		svc.Clock = r.clock
		if _, err := svc.ScanDrift(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Change 1: only the footer, which the owners page is about.
		f.point("main", b)
		mustSync(t, s, "kb")
		first, err := svc.ScanDrift(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Change 2: the retention value, which the retention page names.
		f.point("main", c)
		mustSync(t, s, "kb")
		second, err = svc.ScanDrift(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return first, second
	}
	t.Run("on", func(t *testing.T) {
		first, second := run(t, true)
		if first.CandidatesCreated != 1 || first.Unrelated != 1 {
			t.Fatalf("footer change: %+v", first)
		}
		if second.CandidatesCreated != 1 || second.Unrelated != 1 {
			t.Fatalf("retention change: %+v", second)
		}
	})
	t.Run("off", func(t *testing.T) {
		first, second := run(t, false)
		if first.CandidatesCreated != 2 || first.Unrelated != 0 || second.Unrelated != 0 {
			t.Fatalf("object-level drift changed: %+v %+v", first, second)
		}
	})
}

// A change whose previous content is no longer held is relevant to every item
// that cites the object: the check never rules out what it cannot read.
func TestDriftRelevanceWithoutThePreviousContentIsRelevant(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(0xa1), sha(0xb2)
	f.commit(a, map[string]string{"docs/cfg.yaml": "footer_note: v1\n"})
	f.commit(b, map[string]string{"docs/cfg.yaml": "footer_note: v2\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	r.releaseWithBodies(map[string][]string{"kb://synthetic/x": {"https://github.com/acme/docs/blob/" + a + "/docs/cfg.yaml"}},
		map[string]string{"kb://synthetic/x": "Nothing in common."})
	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true, DriftRelevance: true})
	svc.Clock = r.clock
	if _, err := svc.ScanDrift(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.point("main", b)
	mustSync(t, s, "kb")
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM source_snapshots WHERE workspace_id=$1 AND content LIKE '%v1%'`, r.ws)
		return err
	})
	res, err := svc.ScanDrift(t.Context())
	if err != nil || res.CandidatesCreated != 1 || res.Unrelated != 0 {
		t.Fatalf("unreadable previous content: %+v %v", res, err)
	}
}
