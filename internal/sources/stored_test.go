package sources_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const blobURL = "https://github.com/acme/docs/blob/"

func (r *rig) cited(resources []string, proposed ...sources.StoredVersion) map[string]sources.StoredEvidence {
	r.t.Helper()
	found, err := r.store().CitedEvidence(context.Background(), resources, proposed)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]sources.StoredEvidence{}
	for _, e := range found {
		out[e.Location+"@"+e.Revision] = e
	}
	return out
}

func (r *rig) age() {
	r.t.Helper()
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET observed_at = observed_at - interval '90 days' WHERE workspace_id=$1`, r.ws)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

func pinnedGitHub(f *fakeGitHub, id, pin string) config.Source {
	src := trackedGitHub(f, id)
	src.Mode, src.TrackedRef, src.PinSHA, src.Paths = "pinned", "", pin, []string{"docs/a.md"}
	return src
}

// Moving a pin keeps the version pages already cite: it is stored, still
// authoritative, and marked superseded. The provider is not asked again.
func TestCitedEvidenceSurvivesAPinMove(t *testing.T) {
	r, f := newRig(t), newFakeGitHub(t)
	a, b := sha(1), sha(2)
	f.commit(a, map[string]string{"docs/a.md": "first\n"})
	f.commit(b, map[string]string{"docs/a.md": "second\n"})
	mustSync(t, r.syncer([]config.Source{pinnedGitHub(f, "kb", a)}), "kb")
	mustSync(t, r.syncer([]config.Source{pinnedGitHub(f, "kb", b)}), "kb")
	requests := f.requestCount()
	got := r.cited([]string{blobURL + a + "/docs/a.md"})
	old, now := got[loc+"docs/a.md@"+a], got[loc+"docs/a.md@"+b]
	if old.Content != "first\n" || !old.Superseded || old.Classification != "contract" || now.Content != "second\n" || now.Superseded {
		t.Fatalf("cited %+v", got)
	}
	if got := r.cited([]string{blobURL + sha(9) + "/docs/a.md"}); got[loc+"docs/a.md@"+sha(9)].Digest != "" || len(got) != 1 {
		t.Fatalf("a version that was never stored counts as evidence: %+v", got)
	}
	if f.requestCount() != requests {
		t.Fatal("reading evidence contacted the provider")
	}
}

// Retention keeps the current version whole, and a cited old version as a
// receipt that still proves the citation.
func TestCitedEvidenceAfterRetention(t *testing.T) {
	r, f := newRig(t), newFakeGitHub(t)
	a, b := sha(1), sha(2)
	f.commit(a, map[string]string{"docs/a.md": "first\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	release := r.release(map[string][]string{"kb://synthetic/a": {blobURL + a + "/docs/a.md"}})
	if n := r.count(`SELECT count(*) FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2::uuid AND snapshot_id IS NOT NULL`, release); n != 1 {
		t.Fatalf("linked snapshots %d", n)
	}
	f.commit(b, map[string]string{"docs/a.md": "second\n"})
	f.point("main", b)
	mustSync(t, s, "kb")
	r.age()
	if err := r.app.EnforceRetention(t.Context(), r.ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	got := r.cited([]string{blobURL + a + "/docs/a.md", loc + "docs/a.md"})
	old, now := got[loc+"docs/a.md@"+a], got[loc+"docs/a.md@"+b]
	if old.Digest == "" || old.Content != "" || now.Content != "second\n" {
		t.Fatalf("after retention %+v", got)
	}
}

// The operator's classification applies to stored versions as soon as it
// changes, and a revoked source is no evidence.
func TestCitedEvidenceFollowsConfigurationAndRevocation(t *testing.T) {
	r, f := newRig(t), newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{"docs/a.md": "first\n"})
	f.point("main", a)
	src := trackedGitHub(f, "kb")
	mustSync(t, r.syncer([]config.Source{src}), "kb")
	resource := []string{loc + "docs/a.md"}
	src.Classification = map[string]string{}
	r.reconcile(src)
	if got := r.cited(resource)[loc+"docs/a.md@"+a]; got.Classification != "secondary" {
		t.Fatalf("lowered authority: %+v", got)
	}
	src.Classification = map[string]string{"docs/": "policy"}
	r.reconcile(src)
	if got := r.cited(resource)[loc+"docs/a.md@"+a]; got.Classification != "policy" {
		t.Fatalf("raised authority: %+v", got)
	}
	if _, err := r.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "kb", Kind: sources.KindOperator, Reason: "operator-revoked", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	if got := r.cited(resource, sources.StoredVersion{Location: loc + "docs/a.md", Revision: a}); len(got) != 0 {
		t.Fatalf("a revoked source is evidence: %+v", got)
	}
}

// A gap finds the tracked documents its pages cite and those that match its
// words. Unrelated, withdrawn and pinned documents stay out, contract and
// policy text comes before secondary text, and the caller's limit holds.
func TestGapEvidenceSelectsTrackedDocuments(t *testing.T) {
	r, f := newRig(t), newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{
		"docs/cited.md":    "Retention of audit logs is two years.\n",
		"docs/match.md":    "Settlement cutoff is at five in the afternoon.\n",
		"docs/other.md":    "Office plants are watered weekly.\n",
		"docs/gone.md":     "Settlement cutoff was at noon.\n",
		"docs/notes/x.md":  "Someone asked when settlement cutoff happens. The settlement cutoff matters for settlement.\n",
		"docs/notes/x2.md": "it's a 'quoted' | & ! note\n",
	})
	f.point("main", a)
	src := trackedGitHub(f, "kb")
	src.Classification = map[string]string{"docs/": "policy", "docs/notes/": "secondary"}
	mustSync(t, r.syncer([]config.Source{src}), "kb")
	if _, err := r.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "kb", Location: loc + "docs/gone.md", Kind: sources.KindPermissionChange,
		Reason: "object-permission-change", Actor: "ops", Purge: true}); err != nil {
		t.Fatal(err)
	}
	release := r.release(map[string][]string{"kb://synthetic/audit": {loc + "docs/cited.md"}})
	gap := uuid.NewString()
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,knowledge_refs,client_event_id,state,dedupe_signature,failure_signature)
			VALUES($2::uuid,$1,'agent','test','stale-instruction','Settlement cutoff is wrong','it says ''noon'' | & !','the current cutoff',ARRAY['kb://synthetic/audit'],'e1','new','d1','f1')`, r.ws, gap)
		return err
	})
	paths := func(limit int) []string {
		t.Helper()
		found, err := r.store().GapEvidence(t.Context(), gap, release, limit)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(found))
		for _, e := range found {
			if e.Revision != a || e.Digest == "" || e.Content == "" || e.Superseded {
				t.Fatalf("evidence %+v", e)
			}
			out = append(out, strings.TrimPrefix(e.Location, loc+"docs/"))
		}
		return out
	}
	if got := paths(20); !slices.Equal(got, []string{"cited.md", "match.md", "notes/x.md"}) {
		t.Fatalf("selected %v", got)
	}
	if got := paths(2); !slices.Equal(got, []string{"cited.md", "match.md"}) {
		t.Fatalf("limited to %v", got)
	}
	if got := paths(0); len(got) != 0 {
		t.Fatalf("no budget selected %v", got)
	}
	pinned := pinnedGitHub(f, "kb", a)
	r.reconcile(pinned)
	if got := paths(20); len(got) != 0 {
		t.Fatalf("a pinned source was read from storage: %v", got)
	}
}
