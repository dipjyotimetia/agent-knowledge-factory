package sources_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/jackc/pgx/v5"
)

func (r *rig) cursor(source string) string {
	r.t.Helper()
	var c string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT cursor FROM source_checkpoints WHERE workspace_id=$1 AND source_id=$2`, r.ws, source).Scan(&c)
	})
	return c
}

// 31-B: Notion pagination, and an interruption between the page's writes and
// its checkpoint. The committed page is never repeated and the uncommitted one
// is retried exactly once, with nothing skipped or duplicated.
func Test31BNotionPaginationAndInterruptionRetriesExactly(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	for i, id := range []string{"kid-1", "kid-2", "kid-3"} {
		f.put(id, "root-1", fmt.Sprintf("2026-11-0%dT00:00:00Z", i+1), "body of "+id)
	}
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	failed := false
	s.BeforeCheckpoint = func(_ string, page int) error {
		if page == 2 && !failed {
			failed = true
			return errors.New("simulated crash before the checkpoint")
		}
		return nil
	}
	first := mustSync(t, s, "wiki")
	if first.Outcome == "complete" {
		t.Fatalf("the interrupted run reported complete: %+v", first)
	}
	if got := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='wiki'`); got != 3 {
		t.Fatalf("committed changes after the crash = %d, want the first page's 3", got)
	}
	cursorAfterCrash := r.cursor("wiki")
	if cursorAfterCrash == "" {
		t.Fatal("the checkpoint did not advance past the committed page")
	}

	second, err := s.SyncSource(t.Context(), "wiki", "test")
	if err != nil || second.Outcome != "complete" {
		t.Fatalf("resume: %+v %v", second, err)
	}
	if got := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='wiki' AND state='recorded'`); got != 4 {
		t.Fatalf("changes = %d, want 4 (root + three children)", got)
	}
	if got := r.count(`SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND source_id='wiki'`); got != 4 {
		t.Fatalf("snapshots = %d", got)
	}
	if n := f.hitCount("children:root-1:0"); n != 2 {
		t.Fatalf("the committed first page was requested %d times, want the discover read and the block-body read", n)
	}
	if n := f.hitCount("children:root-1:2"); n != 3 {
		t.Fatalf("the later children page was requested %d times, want the body read, the rolled-back discover and one retry", n)
	}
	if n := f.hitCount("page:kid-1"); n != 1 {
		t.Fatalf("a committed page was fetched %d times", n)
	}

	// A repeat scan lists the same pages and records nothing: dedup by version.
	third, err := s.SyncSource(t.Context(), "wiki", "test")
	if err != nil || third.Changes != 0 || third.Snapshots != 0 {
		t.Fatalf("idle scan: %+v %v", third, err)
	}
	// An edit is a new immutable version, and the old one stays.
	f.put("kid-2", "root-1", "2026-12-01T00:00:00Z", "edited body")
	fourth, err := s.SyncSource(t.Context(), "wiki", "test")
	if err != nil || fourth.Changes != 1 || fourth.Snapshots != 1 {
		t.Fatalf("edit scan: %+v %v", fourth, err)
	}
	if got := r.snapshots("notion://kid-2"); len(got) != 2 || got[0].Content == got[1].Content {
		t.Fatalf("snapshots of an edited page: %+v", got)
	}
	// An archived page is a confirmed deletion by its owner: tombstone, and the
	// retained body is purged.
	f.archive("kid-3")
	if _, err := s.SyncSource(t.Context(), "wiki", "test"); err != nil {
		t.Fatal(err)
	}
	if got := r.objectState("wiki", "notion://kid-3"); got != "deleted" {
		t.Fatalf("archived page = %q", got)
	}
	for _, sn := range r.snapshots("notion://kid-3") {
		if sn.Content != "" || !sn.Purged || sn.Digest == "" {
			t.Fatalf("a deleted page kept its body or lost its receipt: %+v", sn)
		}
	}
}

// 31-B: Slack overlap pages are re-read and deduplicated. An edit is a new
// version. A message that simply stops appearing is not inferred deleted.
func Test31BSlackOverlapDedupesAndNeverInfersDeletion(t *testing.T) {
	r := newRig(t)
	f := newFakeSlack(t)
	for _, ts := range []string{"1700000001.000100", "1700000002.000100", "1700000003.000100"} {
		f.add(slackMessage{TS: ts, Text: "message " + ts})
	}
	s := r.syncer([]config.Source{trackedSlack(f, "chat")})
	first := mustSync(t, s, "chat")
	if first.Outcome != "complete" || first.Changes != 3 || first.Snapshots != 3 || first.Pages != 2 {
		t.Fatalf("first scan: %+v", first)
	}
	f.add(slackMessage{TS: "1700000004.000100", Text: "new message"})
	f.edit("1700000002.000100", "message 2 edited", "1700000009.000100")
	f.remove("1700000001.000100")
	second, err := s.SyncSource(t.Context(), "chat", "test")
	if err != nil || second.Outcome != "complete" {
		t.Fatalf("second scan: %+v %v", second, err)
	}
	if seen := f.oldestSeen(); len(seen) == 0 {
		t.Fatal("the second scan did not re-read an overlap window")
	}
	if second.Changes != 2 || second.Snapshots != 2 {
		t.Fatalf("second scan = %+v, want only the new message and the edit", second)
	}
	if got := r.objectState("chat", "slack://C1/1700000001.000100"); got != "active" {
		t.Fatalf("a message missing from the listing was inferred deleted: %q", got)
	}
	if got := r.snapshots("slack://C1/1700000002.000100"); len(got) != 2 {
		t.Fatalf("an edit did not create a second immutable version: %+v", got)
	}
	// An explicit tombstone is a deletion, and Slack withdraws on delete.
	f.tombstone("1700000003.000100")
	if _, err := s.SyncSource(t.Context(), "chat", "test"); err != nil {
		t.Fatal(err)
	}
	if got := r.objectState("chat", "slack://C1/1700000003.000100"); got != "deleted" {
		t.Fatalf("tombstoned message = %q", got)
	}
}

// 31-B: a thread reply is its own pinned snapshot, with the parent timestamp
// in metadata. A reply tombstone deletes that location and nothing else.
func Test31BSlackThreadRepliesArePinnedSeparately(t *testing.T) {
	r := newRig(t)
	f := newFakeSlack(t)
	f.add(slackMessage{
		TS: "1700000001.000100", Text: "parent question", ThreadTS: "1700000001.000100", ReplyCount: 2,
		Replies: []slackMessage{
			{TS: "1700000002.000100", Text: "use the source header", ThreadTS: "1700000001.000100"},
			{TS: "1700000003.000100", Text: "do not copy rows", ThreadTS: "1700000001.000100"},
		},
	})
	s := r.syncer([]config.Source{trackedSlack(f, "chat")})
	first := mustSync(t, s, "chat")
	if first.Outcome != "complete" || first.Changes != 3 || first.Snapshots != 3 {
		t.Fatalf("first scan: %+v", first)
	}
	reply := "slack://C1/1700000002.000100"
	if got := r.snapshots(reply); len(got) != 1 || got[0].Content != "use the source header" {
		t.Fatalf("reply snapshot = %+v", got)
	}
	var meta string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT provider_metadata::text FROM source_snapshots WHERE workspace_id=$1 AND location=$2`, r.ws, reply).Scan(&meta)
	})
	if !strings.Contains(meta, `"parent"`) || !strings.Contains(meta, "1700000001.000100") {
		t.Fatalf("reply metadata = %s", meta)
	}
	second, err := s.SyncSource(t.Context(), "chat", "test")
	if err != nil || second.Changes != 0 || second.Snapshots != 0 {
		t.Fatalf("rescan: %+v %v", second, err)
	}
	f.tombstoneReply("1700000001.000100", "1700000002.000100")
	if _, err := s.SyncSource(t.Context(), "chat", "test"); err != nil {
		t.Fatal(err)
	}
	if got := r.objectState("chat", reply); got != "deleted" {
		t.Fatalf("tombstoned reply = %q", got)
	}
	if got := r.objectState("chat", "slack://C1/1700000001.000100"); got != "active" {
		t.Fatalf("parent was withdrawn with the reply: %q", got)
	}
}

// 31-B: a 429 waits no longer than the bounded backoff, retries a bounded
// number of times, and a source that stays limited stops without skipping or
// advancing past anything it has not stored.
func Test31BRateLimitBackoffIsBoundedAndSkipsNothing(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root")
	for _, id := range []string{"kid-1", "kid-2", "kid-3"} {
		f.put(id, "root-1", "2026-11-02T00:00:00Z", "body "+id)
	}
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})

	// The first page succeeds. Its block walk is allowed to read the later
	// children page once. Every later request for that page is limited, with
	// a Retry-After far beyond the client's bound.
	f.cursorOK = 1
	f.setLaterPageLimit(1000)
	res := mustSync(t, s, "wiki")
	if res.Code != "rate-limited" || res.Outcome != "partial" || res.Pages != 1 {
		t.Fatalf("limited run: %+v", res)
	}
	if len(r.sleeps) == 0 {
		t.Fatal("a 429 did not back off")
	}
	for _, d := range r.sleeps {
		if d > 5*time.Second {
			t.Fatalf("backoff %s exceeds the bound; Retry-After was 120s", d)
		}
	}
	if len(r.sleeps) > 2 {
		t.Fatalf("%d retries for one request, want at most 2", len(r.sleeps))
	}
	if got := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='wiki'`); got != 3 {
		t.Fatalf("%d changes stored, want exactly the first page's 3", got)
	}
	if n := f.hitCount("page:kid-3"); n != 0 {
		t.Fatalf("a limited page was fetched anyway: %d", n)
	}

	f.setLaterPageLimit(0)
	res, err := s.SyncSource(t.Context(), "wiki", "test")
	if err != nil || res.Outcome != "complete" {
		t.Fatalf("after the limit lifted: %+v %v", res, err)
	}
	if got := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='wiki' AND state='recorded'`); got != 4 {
		t.Fatalf("%d changes after recovery, want 4 with nothing skipped", got)
	}

	// A permanently limited source fails without recording anything.
	g := newFakeNotion(t)
	g.put("root-9", "", "2026-11-01T00:00:00Z", "root")
	g.setLimit(1000, "1")
	s2 := r.syncer([]config.Source{trackedNotion(g, "wiki2", "root-9")})
	res = mustSync(t, s2, "wiki2")
	if res.Code != "rate-limited" || res.Outcome == "complete" {
		t.Fatalf("always limited: %+v", res)
	}
	if got := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND source_id='wiki2'`); got != 0 {
		t.Fatalf("%d changes recorded for a source that never answered", got)
	}
}

// A tracked Notion scan lists every root and all of its child pages, so a
// child page that leaves the root (moved under a private parent, or
// hard-deleted) is tombstoned by absence. An empty listing never is.
func TestNotionChildLeavingRootIsTombstoned(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root text")
	for _, id := range []string{"kid-1", "kid-2", "kid-3"} {
		f.put(id, "root-1", "2026-11-01T00:00:00Z", "body of "+id)
	}
	s := r.syncer([]config.Source{trackedNotion(f, "wiki", "root-1")})
	if res := mustSync(t, s, "wiki"); res.Outcome != "complete" {
		t.Fatalf("first scan: %+v", res)
	}
	f.mu.Lock()
	f.children["root-1"] = []string{"kid-1", "kid-3"}
	f.pages["kid-2"].Parent = "private-parent"
	f.mu.Unlock()
	if res := mustSync(t, s, "wiki"); res.Outcome != "complete" || res.Tombstones != 1 {
		t.Fatalf("scan after the move: %+v", res)
	}
	if got := r.objectState("wiki", "notion://kid-2"); got != "deleted" {
		t.Fatalf("moved page = %q, want deleted", got)
	}
	for _, id := range []string{"root-1", "kid-1", "kid-3"} {
		if got := r.objectState("wiki", "notion://"+id); got != "active" {
			t.Fatalf("%s = %q", id, got)
		}
	}
}
