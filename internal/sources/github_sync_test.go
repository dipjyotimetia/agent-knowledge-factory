package sources_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/jackc/pgx/v5"
)

const loc = "github://acme/docs/"

// 31-A: the tracked ref moves A to B. Snapshot A is untouched, B is fetched
// once, a deletion and a rename each leave a tombstone, and a pinned source
// stays at A.
func Test31ATrackedRefMovesAndSnapshotsStayImmutable(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(0xa1), sha(0xb2)
	f.commit(a, map[string]string{"docs/a.md": "alpha v1\n", "docs/b.md": "beta\n", "docs/old.md": "moves\n", "other/x.md": "outside scope"})
	f.commit(b, map[string]string{"docs/a.md": "alpha v2\n", "docs/new.md": "moves\n", "docs/c.md": "gamma\n", "other/x.md": "outside scope"})
	f.point("main", a)
	tracked := trackedGitHub(f, "kb")
	pinned := tracked
	pinned.ID, pinned.Mode, pinned.TrackedRef, pinned.PinSHA, pinned.Paths = "kb-pinned", "pinned", "", a, []string{"docs/a.md"}
	s := r.syncer([]config.Source{tracked, pinned})

	first := mustSync(t, s, "kb")
	if first.Outcome != "complete" || first.Snapshots != 3 || first.Changes != 3 {
		t.Fatalf("first scan: %+v", first)
	}
	snapA := r.snapshots(loc + "docs/a.md")
	if len(snapA) != 1 || snapA[0].Revision != a || snapA[0].Content != "alpha v1\n" || snapA[0].SourceID != "kb" || snapA[0].Provider != "github" {
		t.Fatalf("snapshot A = %+v", snapA)
	}
	if outside := r.snapshots(loc + "other/x.md"); len(outside) != 0 {
		t.Fatalf("a path outside the allowlist was stored: %+v", outside)
	}

	f.point("main", b)
	second, err := s.SyncSource(context.Background(), "kb", "test")
	if err != nil || second.Outcome != "complete" {
		t.Fatalf("second scan: %+v %v", second, err)
	}
	// a.md modified, new.md renamed-to, c.md added: three upserts. b.md removed
	// and old.md renamed-from: two tombstones.
	if second.Snapshots != 3 || second.Tombstones != 2 {
		t.Fatalf("second scan counts: %+v", second)
	}
	snaps := r.snapshots(loc + "docs/a.md")
	if len(snaps) != 2 || snaps[0].Revision != a || snaps[0].Content != "alpha v1\n" || snaps[0].Digest != snapA[0].Digest || snaps[1].Revision != b || snaps[1].Content != "alpha v2\n" {
		t.Fatalf("snapshots after move: %+v", snaps)
	}
	if n := f.fetchCount("docs/a.md", b); n != 1 {
		t.Fatalf("B was fetched %d times", n)
	}
	if n := f.fetchCount("docs/a.md", a); n != 1 {
		t.Fatalf("A was fetched %d times", n)
	}
	for _, path := range []string{"docs/b.md", "docs/old.md"} {
		if got := r.objectState("kb", loc+path); got != "deleted" {
			t.Fatalf("%s is %q, want a tombstone", path, got)
		}
	}
	var renamed, removed int
	for _, c := range r.changes("kb") {
		if c.Kind == "delete" && c.PrevDigest == "" {
			t.Fatalf("a tombstone lost the digest it replaced: %+v", c)
		}
		switch c.Detail {
		case "renamed-from":
			renamed++
		case "removed":
			removed++
		}
	}
	if renamed != 1 || removed != 1 {
		t.Fatalf("tombstones: renamed-from=%d removed=%d", renamed, removed)
	}

	// A third sync with nothing new fetches nothing and records nothing.
	before := f.requestCount()
	third, err := s.SyncSource(context.Background(), "kb", "test")
	if err != nil || third.Changes != 0 || third.Snapshots != 0 {
		t.Fatalf("idle scan: %+v %v", third, err)
	}
	if n := f.fetchCount("docs/a.md", b); n != 1 {
		t.Fatalf("B was fetched %d times after an idle scan", n)
	}
	if delta := f.requestCount() - before; delta != 2 { // permission check and ref resolution; the head is unchanged, so no diff
		t.Fatalf("an idle scan made %d requests, want 2", delta)
	}

	// The pinned source stays at A however far the ref moved, and never
	// resolves a ref.
	pinRes := mustSync(t, s, "kb-pinned")
	if pinRes.Outcome != "complete" || pinRes.Snapshots != 0 && pinRes.Snapshots != 1 {
		t.Fatalf("pinned scan: %+v", pinRes)
	}
	pinSnaps := 0
	for _, sn := range r.snapshots(loc + "docs/a.md") {
		if sn.SourceID == "kb-pinned" {
			pinSnaps++
			if sn.Revision != a || sn.Content != "alpha v1\n" {
				t.Fatalf("pinned snapshot drifted: %+v", sn)
			}
		}
	}
	if pinSnaps != 1 {
		t.Fatalf("pinned snapshots = %d", pinSnaps)
	}
	if again := mustSync(t, s, "kb-pinned"); again.Changes != 0 || again.Snapshots != 0 {
		t.Fatalf("pinned source changed on a repeat sync: %+v", again)
	}
}

// 31-A: a history that is not a fast-forward falls back to a bounded full
// rescan, flags it, and tombstones what the complete listing no longer has.
func Test31ANonFastForwardTriggersFullRescan(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(1), sha(2)
	f.commit(a, map[string]string{"docs/keep.md": "keep\n", "docs/gone.md": "gone\n"})
	f.commit(b, map[string]string{"docs/keep.md": "keep\n", "docs/fresh.md": "fresh\n"})
	f.diverged[b] = true
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	f.point("main", b)
	res, err := s.SyncSource(context.Background(), "kb", "test")
	if err != nil || res.Outcome != "complete" || res.Flag != "non-fast-forward" {
		t.Fatalf("rescan: %+v %v", res, err)
	}
	if got := r.objectState("kb", loc+"docs/gone.md"); got != "deleted" {
		t.Fatalf("gone.md = %q after a rescan that no longer lists it", got)
	}
	if got := r.objectState("kb", loc+"docs/fresh.md"); got != "active" {
		t.Fatalf("fresh.md = %q", got)
	}
	// keep.md has the same blob id at B, so a rescan does not fetch it again.
	if n := f.fetchCount("docs/keep.md", b); n != 0 {
		t.Fatalf("an unchanged file was refetched %d times by the rescan", n)
	}
	if n := r.count(`SELECT full_rescans FROM source_checkpoints WHERE workspace_id=$1 AND source_id='kb'`); n != 1 {
		t.Fatalf("full_rescans = %d", n)
	}
}

// A listing that comes back empty while objects are known is treated as an
// outage or misconfiguration, never as a mass deletion.
func Test31AEmptyListingNeverDeletesEverything(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(1), sha(2)
	f.commit(a, map[string]string{"docs/one.md": "1\n", "docs/two.md": "2\n"})
	f.commit(b, map[string]string{"elsewhere/x.md": "x\n"})
	f.diverged[b] = true
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	f.point("main", b)
	if _, err := s.SyncSource(context.Background(), "kb", "test"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"docs/one.md", "docs/two.md"} {
		if got := r.objectState("kb", loc+p); got != "active" {
			t.Fatalf("%s = %q after an empty listing", p, got)
		}
	}
}

// 31-C: the same path from two sources never collides, and every snapshot is
// stored under the connection of the source that produced it.
func Test31CSamePathFromTwoSourcesDoesNotCollide(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(0xa)
	f.commit(a, map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", a)
	one := trackedGitHub(f, "one")
	two := one
	two.ID, two.Mode, two.TrackedRef, two.PinSHA, two.Paths = "two", "pinned", "", a, []string{"docs/a.md"}
	s := r.syncer([]config.Source{one, two})
	mustSync(t, s, "one")
	mustSync(t, s, "two")
	snaps := r.snapshots(loc + "docs/a.md")
	if len(snaps) != 2 || snaps[0].Revision != a || snaps[1].Revision != a || snaps[0].ID == snaps[1].ID {
		t.Fatalf("snapshots = %+v", snaps)
	}
	seen := map[string]string{}
	for _, sn := range snaps {
		if sn.Connection == "" || sn.Provider != "github" || sn.Identity != "proven" {
			t.Fatalf("snapshot identity: %+v", sn)
		}
		if sn.Connection == seen[sn.SourceID] || (sn.SourceID == "one" && sn.Connection != sourcesConnectionID(r.ws, "one")) ||
			(sn.SourceID == "two" && sn.Connection != sourcesConnectionID(r.ws, "two")) {
			t.Fatalf("wrong connection for %s: %+v", sn.SourceID, sn)
		}
		seen[sn.SourceID] = sn.Connection
	}
	// No constant GitHub connection exists for the workspace.
	if n := r.count(`SELECT count(*) FROM source_connections WHERE workspace_id=$1 AND source_id IS NULL`); n != 0 {
		t.Fatalf("%d unregistered connections", n)
	}
}

// 31-D: a transient failure of the provider's content API aborts the page
// without moving the checkpoint, so nothing is skipped, and it is not
// recorded as a deletion.
func Test31FProviderOutageIsRecordedNotDeletion(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a, b := sha(1), sha(2)
	f.commit(a, map[string]string{"docs/a.md": "v1\n", "docs/b.md": "v1\n"})
	f.commit(b, map[string]string{"docs/a.md": "v2\n", "docs/b.md": "v1\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	f.point("main", b)
	f.setContentsStatus(503)
	res, err := s.SyncSource(context.Background(), "kb", "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == "complete" || res.Code != "provider-unavailable" {
		t.Fatalf("outage result: %+v", res)
	}
	if got := r.objectState("kb", loc+"docs/a.md"); got != "active" {
		t.Fatalf("an outage tombstoned a.md: %q", got)
	}
	if n := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='kb' AND kind='delete'`); n != 0 {
		t.Fatalf("%d deletions recorded during an outage", n)
	}
	if n := r.count(`SELECT consecutive_failures FROM source_checkpoints WHERE workspace_id=$1 AND source_id='kb'`); n != 1 {
		t.Fatalf("failures = %d, want the outage recorded", n)
	}
	// The next run resumes from the same cursor and loses nothing.
	f.setContentsStatus(0)
	res, err = s.SyncSource(context.Background(), "kb", "test")
	if err != nil || res.Outcome != "complete" || res.Snapshots != 1 {
		t.Fatalf("recovery: %+v %v", res, err)
	}
	if snaps := r.snapshots(loc + "docs/a.md"); len(snaps) != 2 || !strings.Contains(snaps[1].Content, "v2") {
		t.Fatalf("recovered snapshots: %+v", snaps)
	}
	if n := r.count(`SELECT consecutive_failures FROM source_checkpoints WHERE workspace_id=$1 AND source_id='kb'`); n != 0 {
		t.Fatalf("failures not cleared after recovery: %d", n)
	}
	_ = pgx.ErrNoRows
}

// 31-B: a 429 from GitHub backs off for no longer than the bound, retries a
// bounded number of times, and loses nothing.
func Test31BGitHubRateLimitBackoffIsBounded(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	f.setRateLimit(2, "120")
	res := mustSync(t, s, "kb")
	if res.Outcome != "complete" || res.Snapshots != 1 {
		t.Fatalf("after two limited responses: %+v", res)
	}
	if len(r.sleeps) != 2 {
		t.Fatalf("sleeps = %v", r.sleeps)
	}
	for _, d := range r.sleeps {
		if d > 2*time.Second {
			t.Fatalf("backoff %s exceeds the bound", d)
		}
	}
	// A source that stays limited stops without a change and without moving on.
	f.setRateLimit(1000, "1")
	f.commit(sha(2), map[string]string{"docs/a.md": "alpha v2\n"})
	f.point("main", sha(2))
	res = mustSync(t, s, "kb")
	if res.Code != "rate-limited" || res.Outcome == "complete" {
		t.Fatalf("always limited: %+v", res)
	}
	if got := r.snapshots(loc + "docs/a.md"); len(got) != 1 {
		t.Fatalf("snapshots while limited: %+v", got)
	}
}
