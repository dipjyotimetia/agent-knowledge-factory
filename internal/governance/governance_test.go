package governance_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/jackc/pgx/v5"
)

type recordingStarter struct {
	mu      sync.Mutex
	started []string
}

func (s *recordingStarter) StartInvestigation(_ context.Context, gap string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, gap)
	return nil
}

// conflictingTree is a contract that says eventId and a wiki page that says
// movementId, about one entity, plus an unrelated entity that says another
// value for the same predicate.
func conflictingTree() map[string]string {
	return map[string]string{
		"contract.md": note("Contract", owned+"x-akf-entity: ledger\n", "Consumers must deduplicate by `eventId`.", contractDoc),
		"wiki.md":     note("Wiki", owned+"x-akf-entity: ledger\n", "Consumers must deduplicate by `movementId`.", wikiDoc),
		"other.md":    note("Other", owned+"x-akf-entity: billing\n", "Consumers must deduplicate by `invoiceId`.", wikiDoc),
	}
}

// 33-A: overlapping authoritative different values create one conflict, one
// candidate and one gap. A repeated scan and a repeated dispatch add nothing.
func Test33AOverlappingValuesMakeOneConflictAndOneGap(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	ctx := t.Context()
	res, err := r.store().Scan(ctx)
	if err != nil || res.Items != 3 || res.Opened != 1 || res.Seen != 1 {
		t.Fatalf("scan %+v %v", res, err)
	}
	list, err := r.store().Conflicts(ctx, "", "", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("conflicts %+v %v", list, err)
	}
	c := list[0]
	if c.Entity != "ledger" || c.Predicate != "dedupe-key" || c.Resolution != "correction-candidate" || len(c.Targets) != 1 || c.Targets[0] != "kb://t/wiki" ||
		c.Status != "open" || c.Policy != r.pol.Version() {
		t.Fatalf("conflict %+v", c)
	}
	// The unrelated entity makes no conflict, and claims carry server-assigned rank.
	var rank int
	var rule string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT authority_rank, authority_rule FROM knowledge_claims WHERE workspace_id=$1 AND knowledge_uri='kb://t/contract'`, r.ws).Scan(&rank, &rule)
	})
	if rank != 100 || rule != "contract-rule" {
		t.Fatalf("rank %d rule %q", rank, rule)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1 AND knowledge_uri='kb://t/wiki' AND authority_rank=0`); n != 1 {
		t.Fatalf("secondary claim rank")
	}
	again, err := r.store().Scan(ctx)
	if err != nil || again.Opened != 0 || again.Seen != 1 {
		t.Fatalf("repeat scan %+v %v", again, err)
	}
	if n := r.count(`SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1`); n != 1 {
		t.Fatalf("conflicts %d", n)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1`); n != 3 {
		t.Fatalf("claims %d", n)
	}

	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true})
	svc.Clock = r.clock
	starter := &recordingStarter{}
	svc.Gaps, svc.Starter = gaps.NewService(r.app), starter
	cres, err := svc.ScanConflicts(ctx)
	if err != nil || cres.CandidatesCreated != 1 || cres.BecameEligible != 1 {
		t.Fatalf("conflict scan %+v %v", cres, err)
	}
	for range 2 {
		if again, err := svc.ScanConflicts(ctx); err != nil || again.Read != 0 {
			t.Fatalf("repeat conflict scan %+v %v", again, err)
		}
	}
	disp, err := svc.Dispatch(ctx)
	if err != nil || disp.Claimed != 1 || disp.Created != 1 || disp.Started != 1 || len(starter.started) != 1 {
		t.Fatalf("dispatch %+v %v", disp, err)
	}
	if disp, err = svc.Dispatch(ctx); err != nil || disp.Claimed != 0 || len(starter.started) != 1 {
		t.Fatalf("second dispatch %+v %v", disp, err)
	}
	if n := r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND category='contradictory-sources'`); n != 1 {
		t.Fatalf("gaps %d", n)
	}
	var summary, observed, expected string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT summary, observed, expected FROM gap_reports WHERE workspace_id=$1`, r.ws).Scan(&summary, &observed, &expected)
	})
	if !strings.Contains(summary, "dedupe-key") || !strings.Contains(observed, "kb://t/wiki") || !strings.Contains(expected, "reviewer") {
		t.Fatalf("gap text: %q %q %q", summary, observed, expected)
	}
	// Sending the same conflict through a second scan after the gap exists
	// still creates nothing, and a resolved conflict retires an unlinked candidate.
	if res, err := svc.ScanConflicts(ctx); err != nil || res.CandidatesCreated != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

// 33-B: equal authority and unknown authority escalate to the owner, open a
// review task, rewrite nothing and are never resolved by a model.
func Test33BEscalationOpensOwnerTaskAndRewritesNothing(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{
		"a.md": note("A", owned+"x-akf-entity: ledger\n", "Consumers must deduplicate by `eventId`.", contractDoc),
		"b.md": note("B", "x-akf-owner: team-b\nx-akf-domain: payments\nx-akf-entity: ledger\n", "Consumers must deduplicate by `movementId`.", contractDoc),
	})
	ctx := t.Context()
	if _, err := r.store().Scan(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := r.store().Conflicts(ctx, "open", "", 10)
	if len(list) != 1 || list[0].Resolution != "escalated" || list[0].Reason != "equal-authority" || len(list[0].Targets) != 0 || len(list[0].Owners) != 2 {
		t.Fatalf("%+v", list)
	}
	tasks, err := r.store().ReviewTasks(ctx, "", 10)
	if err != nil || len(tasks) != 1 || tasks[0].Kind != "conflict" || tasks[0].Owner != "team-a" || tasks[0].ConflictID != list[0].ID {
		t.Fatalf("tasks %+v %v", tasks, err)
	}
	if n := r.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`); n != 0 {
		t.Fatal("an escalated conflict produced a proposal")
	}
	if err := r.operator().Acknowledge(ctx, "conflict", list[0].ID, "ops"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.store().Conflicts(ctx, "acknowledged", "", 10); len(got) != 1 {
		t.Fatal("not acknowledged")
	}
	// Acknowledging resolves nothing: a scan keeps it acknowledged, not open or resolved.
	if res, err := r.store().Scan(ctx); err != nil || res.Resolved != 0 || res.Opened != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got, _ := r.store().Conflicts(ctx, "acknowledged", "", 10); len(got) != 1 {
		t.Fatal("acknowledgement was lost")
	}
	// A reviewed release that removes the disagreement resolves it.
	r.install(map[string]string{
		"a.md": note("A", owned+"x-akf-entity: ledger\n", "Consumers must deduplicate by `eventId`.", contractDoc),
		"b.md": note("B", "x-akf-owner: team-b\nx-akf-domain: payments\nx-akf-entity: ledger\n", "Consumers must deduplicate by `eventId`.", contractDoc),
	})
	if res, err := r.store().Scan(ctx); err != nil || res.Resolved != 1 || res.Seen != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if n := r.count(`SELECT count(*) FROM review_tasks WHERE workspace_id=$1 AND state='closed' AND close_reason='conflict-resolved'`); n != 1 {
		t.Fatalf("task not closed")
	}
	if n := r.count(`SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind IN ('conflict-opened','conflict-acknowledged','conflict-resolved')`); n != 3 {
		t.Fatalf("events %d", n)
	}
}

// A conflict that was resolved before its candidate became a gap does not make
// one, and the unlinked candidate is retired.
func Test33AResolvedConflictRetiresUnlinkedCandidate(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	ctx := t.Context()
	if _, err := r.store().Scan(ctx); err != nil {
		t.Fatal(err)
	}
	svc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true})
	svc.Clock = r.clock
	if res, err := svc.ScanConflicts(ctx); err != nil || res.CandidatesCreated != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	r.install(map[string]string{"contract.md": conflictingTree()["contract.md"]})
	if res, err := r.store().Scan(ctx); err != nil || res.Resolved != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err := svc.ScanConflicts(ctx); err != nil || res.Retired != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	starter := &recordingStarter{}
	svc.Gaps, svc.Starter = gaps.NewService(r.app), starter
	if disp, err := svc.Dispatch(ctx); err != nil || disp.Claimed != 0 || len(starter.started) != 0 {
		t.Fatalf("a resolved conflict became a gap: %+v %v", disp, err)
	}
}

// 33-C: the scheduler opens a review task inside the lead window, records
// overdue and expiry once, closes a task only when a release shows the review,
// and never touches last_reviewed. Time is the injected clock.
func Test33CSchedulerReviewTasksAndExpiry(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{
		"soon.md":    note("Soon", owned+"x-akf-review-due: 2026-06-10\n", "Soon due."),
		"far.md":     note("Far", owned+"x-akf-review-due: 2026-12-01\n", "Far due."),
		"expires.md": note("Expires", owned+"x-akf-valid-until: 2026-06-03\n", "Expires."),
		"legacy.md":  note("Legacy", "", "No lifecycle metadata."),
	})
	ctx := t.Context()
	res, err := r.store().Schedule(ctx)
	if err != nil || res.TasksOpened != 1 || res.ReviewDue != 1 || res.Overdue != 0 || res.Expired != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if res, err = r.store().Schedule(ctx); err != nil || res.TasksOpened != 0 || res.EventsAdded != 0 {
		t.Fatalf("a repeat schedule wrote again: %+v %v", res, err)
	}
	if got := r.searchURIs("Expires"); len(got) != 1 {
		t.Fatalf("before expiry: %v", got)
	}
	r.advance(48 * time.Hour) // 2026-06-03 12:00 is past valid_until
	if got := r.searchURIs("Expires"); len(got) != 0 {
		t.Fatalf("an expired item is served: %v", got)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/expires", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("expired get: %v", err)
	}
	res, err = r.store().Schedule(ctx)
	if err != nil || res.Expired != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	r.advance(10 * 24 * time.Hour) // 2026-06-13: soon.md is overdue
	res, err = r.store().Schedule(ctx)
	if err != nil || res.Overdue != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	items, err := r.store().Items(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, it := range items {
		states[it.URI] = it.State
	}
	if states["kb://t/soon"] != governance.StateReviewOverdue || states["kb://t/far"] != governance.StateServed ||
		states["kb://t/expires"] != governance.StateExpired || states["kb://t/legacy"] != governance.StateServed {
		t.Fatalf("states %v", states)
	}
	// Ordinary stale guidance is served with a warning, not denied.
	hits, err := r.reader().Search(ctx, r.ws, "Soon due", "", 5)
	if err != nil || len(hits) != 1 || !contains(hits[0].Warnings, "review-overdue") {
		t.Fatalf("%+v %v", hits, err)
	}
	// A release that moves review_due without a human review does not close the task.
	r.install(map[string]string{"soon.md": note("Soon", owned+"x-akf-review-due: 2027-06-10\n", "Soon due.")})
	if res, err = r.store().Schedule(ctx); err != nil || res.TasksClosed != 0 {
		t.Fatalf("a task closed without a human review: %+v %v", res, err)
	}
	// With a human verification inside the window it closes. last_reviewed is the
	// Git event, not the time of indexing.
	verified := owned + "x-akf-review-due: 2027-06-10\ngenerated: {by: \"agent:curator\", at: \"2026-05-01T00:00:00Z\"}\nverified: {by: \"human:ana\", at: \"2026-06-05T00:00:00Z\"}\n"
	r.install(map[string]string{"soon.md": note("Soon", verified, "Soon due.")})
	if res, err = r.store().Schedule(ctx); err != nil || res.TasksClosed != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	r.advance(30 * 24 * time.Hour) // indexing later does not move last_reviewed
	r.install(map[string]string{"soon.md": note("Soon", verified, "Soon due.")})
	got, err := r.reader().Get(ctx, r.ws, "kb://t/soon", "")
	if err != nil || got.LastReviewed != "2026-06-05T00:00:00Z" || got.Lifecycle == nil || got.Lifecycle.LastReviewed != "2026-06-05T00:00:00Z" {
		t.Fatalf("last_reviewed %q %+v %v", got.LastReviewed, got.Lifecycle, err)
	}
	unreviewed, err := r.reader().Search(ctx, r.ws, "Soon due", "", 5)
	_ = unreviewed
	if err != nil {
		t.Fatal(err)
	}
}

func contains(list []string, want string) bool {
	return slices.Contains(list, want)
}

// 33-C: an item that was never reviewed by a person has no last_reviewed, and
// reindexing it later does not invent one.
func Test33CIndexingNeverSetsLastReviewed(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{"n.md": note("N", owned, "Never reviewed.")})
	r.advance(90 * 24 * time.Hour)
	r.install(map[string]string{"n.md": note("N", owned, "Never reviewed.")})
	got, err := r.reader().Get(t.Context(), r.ws, "kb://t/n", "")
	if err != nil || got.LastReviewed != "" || got.Lifecycle == nil || got.Lifecycle.LastReviewed != "" {
		t.Fatalf("%+v %v", got, err)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_items WHERE workspace_id=$1 AND last_reviewed_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d items have a review time", n)
	}
}

// 33-C: critical guidance past its review date is denied at once and ordinary
// guidance is warned about, in search and in get, by the injected clock.
func Test33CStaleCriticalIsDeniedOrdinaryWarned(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{
		"crit.md": note("Critical rule", owned+"x-akf-criticality: critical\nx-akf-review-due: 2026-06-05\n", "Critical rule text."),
		"ord.md":  note("Ordinary rule", owned+"x-akf-review-due: 2026-06-05\n", "Ordinary rule text."),
	})
	ctx := t.Context()
	if got := r.searchURIs("rule"); len(got) != 2 {
		t.Fatalf("before the review date: %v", got)
	}
	r.advance(5 * 24 * time.Hour) // 2026-06-06 12:00: past the review day
	if got := r.searchURIs("rule"); len(got) != 1 || got[0] != "kb://t/ord" {
		t.Fatalf("after the review date: %v", got)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/crit", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("stale critical get: %v", err)
	}
	it, err := r.reader().Get(ctx, r.ws, "kb://t/ord", "")
	if err != nil || !contains(it.Warnings, "review-overdue") {
		t.Fatalf("%+v %v", it, err)
	}
}

// 33-D: an operator withdrawal denies the item on every read path, advances
// the generation, leaves other items available and keeps its history.
func Test33DWithdrawalDeniesEveryReadPath(t *testing.T) {
	r := newRig(t, testPolicy(t))
	releaseID, sha := r.install(map[string]string{
		"bad.md":  note("Bad guidance", owned, "Bad guidance says use the old topic."),
		"good.md": note("Good guidance", owned, "Good guidance says use the new topic."),
	})
	ctx := t.Context()
	if got := r.searchURIs("guidance"); len(got) != 2 {
		t.Fatalf("before: %v", got)
	}
	var before int64
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT publication_generation FROM workspaces WHERE id=$1`, r.ws).Scan(&before)
	})
	// The runtime role is refused; so is anything that is not a kb:// URI.
	if _, err := r.store().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"}); !errors.Is(err, governance.ErrOperatorRequired) {
		t.Fatalf("runtime role withdrew: %v", err)
	}
	for _, bad := range []governance.WithdrawRequest{{URI: "http://x", Reason: "incident", Actor: "ops"}, {URI: "kb://t/bad", Reason: "Bad Reason", Actor: "ops"}, {URI: "kb://t/bad", Reason: "incident"}} {
		if _, err := r.operator().Withdraw(ctx, bad); !errors.Is(err, governance.ErrInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	if _, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/nothing", Reason: "incident", Actor: "ops"}); !errors.Is(err, governance.ErrUnknownItem) {
		t.Fatalf("unknown item: %v", err)
	}
	res, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"})
	if err != nil || res.NoChange || !res.InActiveRelease || res.GenerationAfter != before+1 {
		t.Fatalf("%+v %v", res, err)
	}
	if again, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"}); err != nil || !again.NoChange || again.ID != res.ID {
		t.Fatalf("repeat %+v %v", again, err)
	}
	// Search and get, with and without the explicit active revision.
	if got := r.searchURIs("guidance"); len(got) != 1 || got[0] != "kb://t/good" {
		t.Fatalf("search: %v", got)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/bad", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/bad", sha); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("get by explicit sha: %v", err)
	}
	hits, err := r.reader().Published().SearchRevision(ctx, r.ws, "Bad guidance", "", 5, sha)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.URI == "kb://t/bad" {
			t.Fatalf("search by explicit sha returned the withdrawn item")
		}
	}
	// A pinned historical (baseline) read is denied too.
	base := r.reader().BaselineForEvaluation(r.ws, releaseID, sha)
	baseHits, err := base.Search(ctx, "Bad guidance", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range baseHits {
		if h.URI == "kb://t/bad" {
			t.Fatalf("baseline search returned the withdrawn item")
		}
	}
	if _, err := base.Get(ctx, "kb://t/bad"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("baseline get: %v", err)
	}
	if _, err := base.Get(ctx, "kb://t/good"); err != nil {
		t.Fatalf("an unaffected item became unavailable: %v", err)
	}
	// The curator's pinned tree omits the file.
	paths, err := investigation.Store{DB: r.app, Workspace: r.ws}.WithdrawnPaths(ctx, releaseID)
	if err != nil || len(paths) != 1 || paths[0] != "bad.md" {
		t.Fatalf("withdrawn paths %v %v", paths, err)
	}
	// Claims are not extracted from an item that is not served.
	if res, err := r.store().Scan(ctx); err != nil || res.Items != 1 {
		t.Fatalf("scan read a withdrawn item: %+v %v", res, err)
	}
	// History is retained and holds reason codes only.
	if n := r.count(`SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind='withdrawn' AND reason_code='incident' AND actor='ops' AND generation=$2`, before+1); n != 1 {
		t.Fatalf("event")
	}
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='knowledge-withdrawn'`); n != 1 {
		t.Fatalf("audit")
	}
	// The runtime role cannot insert, edit or delete a withdrawal.
	for _, stmt := range []string{
		`INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,withdrawn_by,generation_after) VALUES('` + r.ws + `',gen_random_uuid(),'kb://t/good','incident','x',1)`,
		`UPDATE knowledge_withdrawals SET reason_code='other'`, `UPDATE knowledge_withdrawals SET active=false`, `DELETE FROM knowledge_withdrawals`,
		`UPDATE knowledge_lifecycle_events SET reason_code='other'`, `DELETE FROM knowledge_lifecycle_events`,
	} {
		err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, stmt)
			return err
		})
		if err == nil {
			t.Errorf("the runtime role ran %q", stmt)
		}
	}
}

// 33-D: a withdrawal is lifted only by a release that changes the withdrawn
// text. The same text, a missing item and a metadata-only change do not lift it.
func Test33DRemediationLiftsOnlyAChangedText(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{"bad.md": note("Bad guidance", owned, "Bad guidance says use the old topic.")})
	ctx := t.Context()
	if _, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	lift := func(release, sha string) []string {
		t.Helper()
		var lifted []string
		r.tx(func(ctx context.Context, tx pgx.Tx) error {
			var err error
			lifted, err = governance.LiftTx(ctx, tx, r.ws, release, sha, r.pol.Version())
			return err
		})
		return lifted
	}
	// The same text again: still withdrawn, and a read of the new release is denied.
	id2, sha2 := r.install(map[string]string{"bad.md": note("Bad guidance", owned+"x-akf-review-due: 2027-01-01\n", "Bad guidance says use the old topic.")})
	if got := lift(id2, sha2); len(got) != 0 {
		t.Fatalf("lifted by unchanged text: %v", got)
	}
	if got := r.searchURIs("guidance"); len(got) != 0 {
		t.Fatalf("served after an unchanged release: %v", got)
	}
	// An item that is absent stays withdrawn, so re-adding it unchanged is denied.
	id3, sha3 := r.install(map[string]string{"other.md": note("Other", owned, "Other.")})
	if got := lift(id3, sha3); len(got) != 0 {
		t.Fatalf("lifted by absence: %v", got)
	}
	id4, sha4 := r.install(map[string]string{"bad.md": note("Bad guidance", owned, "Bad guidance says use the NEW topic.")})
	// A runtime role cannot lift one by hand.
	if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_withdrawals SET active=false`)
		return err
	}); err == nil {
		t.Fatal("a flag was cleared without a remediation release")
	}
	if got := lift(id4, sha4); len(got) != 1 || got[0] != "kb://t/bad" {
		t.Fatalf("remediation did not lift: %v", got)
	}
	if got := r.searchURIs("guidance"); len(got) != 1 {
		t.Fatalf("after remediation: %v", got)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1 AND NOT active AND lifted_release_id IS NOT NULL AND lift_reason='remediation-release'`); n != 1 {
		t.Fatal("the lift was not recorded")
	}
	if n := r.count(`SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind IN ('withdrawn','reinstated')`); n != 2 {
		t.Fatal("history lost")
	}
	// The same URI can be withdrawn again, and then the history shows both.
	if _, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "regression", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1`); n != 2 {
		t.Fatal("withdrawal history")
	}
}

// A withdrawal denies the withdrawn text at any URI: moving the item to a new
// path unchanged does not serve it again, and a rollback target carrying it is
// listed as withdrawn.
func TestWithdrawalDeniesTheTextAfterARename(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{"bad.md": note("Bad guidance", owned, "Bad guidance says use the old topic.")})
	ctx := t.Context()
	if _, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	_, sha := r.install(map[string]string{
		"bad-v2.md": note("Bad guidance", owned, "Bad guidance says use the old topic."),
		"other.md":  note("Other guidance", owned, "Other guidance is fine."),
	})
	if got := r.searchURIs("guidance"); len(got) != 1 || got[0] != "kb://t/other" {
		t.Fatalf("renamed withdrawn text served: %v", got)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/bad-v2", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("get of the renamed text: %v", err)
	}
	var listed []string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		var err error
		listed, err = governance.WithdrawnInTx(ctx, tx, r.ws, sha)
		return err
	})
	if len(listed) != 1 || listed[0] != "kb://t/bad-v2" {
		t.Fatalf("withdrawn in tree: %v", listed)
	}
}

// 33-D: a source revocation (source connectors) remains the single source decision. This
// only records the transition in the lifecycle history, with no text.
func Test33DSourceRevocationIsRecordedInTheLifecycleHistory(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	ctx := t.Context()
	if _, err := (sources.Store{DB: r.app, Workspace: r.ws, Now: r.clock}).Revoke(ctx, sources.RevokeRequest{SourceID: "wiki", Kind: sources.KindOperator, Reason: "operator-revoked", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	if got := r.searchURIs("deduplicate"); len(got) != 1 || got[0] != "kb://t/contract" {
		t.Fatalf("search after revocation: %v", got)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind='source-withdrawn' AND source_id='wiki' AND reason_code='operator-revoked'`); n != 2 {
		t.Fatalf("lifecycle events %d", n)
	}
	// A scan does not read items the shared decision withdrew, so the stale
	// claim cannot conflict.
	res, err := r.store().Scan(ctx)
	if err != nil || res.Items != 1 || res.Seen != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

// 33-F: concurrent scans of one release write each claim and conflict once.
func Test33FConcurrentScansAreIdempotent(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	const workers = 6
	gate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			<-gate
			_, err := r.store().Scan(context.Background())
			errs <- err
		})
	}
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(`SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1`); n != 1 {
		t.Fatalf("conflicts %d", n)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1`); n != 3 {
		t.Fatalf("claims %d", n)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind='conflict-opened'`); n != 1 {
		t.Fatalf("open events %d", n)
	}
	if n := r.count(`SELECT count(*) FROM review_tasks WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("tasks %d", n)
	}
}

// 33-F: a scan that races a promotion is refused and writes nothing for the
// replaced release. The next scan reads the new release and resolves what is gone.
func Test33FScanOfAReleaseThatChangedIsRefused(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	s := r.store()
	s.AfterLoad = func() { r.install(map[string]string{"x.md": note("X", owned, "X.")}) }
	if _, err := s.Scan(t.Context()); !errors.Is(err, governance.ErrStale) {
		t.Fatalf("scan of a replaced release: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("a refused scan wrote %d conflicts", n)
	}
	if res, err := r.store().Scan(t.Context()); err != nil || res.Seen != 0 || res.Items != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// 33-F: with no policy, nothing carries authority and every conflict is
// escalated. Unaffected items stay available.
func Test33FMissingPolicyFailsClosed(t *testing.T) {
	r := newRig(t, lifecycle.Policy{Patterns: testPolicy(t).Patterns})
	r.install(conflictingTree())
	ctx := t.Context()
	if _, err := r.store().Scan(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := r.store().Conflicts(ctx, "", "", 10)
	if len(list) != 1 || list[0].Resolution != "escalated" || list[0].Reason != "no-authority" || len(list[0].Targets) != 0 {
		t.Fatalf("%+v", list)
	}
	if got := r.searchURIs("deduplicate"); len(got) != 3 {
		t.Fatalf("a missing policy made unrelated items unavailable: %v", got)
	}
}

// 33-F: a narrower scope is never served workspace-wide and a malformed scope
// is refused when the tree is indexed. A stored scope that cannot be read is
// denied at read time too. Neighbours stay available.
func Test33FNarrowOrUnknownScopeIsNotServed(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{
		"team.md": note("Team", owned+"x-akf-scope: team:risk\n", "Scoped guidance."),
		"ws.md":   note("WS", owned+"x-akf-scope: workspace\n", "Scoped guidance."),
		"old.md":  note("Old", owned, "Scoped guidance."),
	})
	ctx := t.Context()
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/team", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("narrow scope served: %v", err)
	}
	if got := r.searchURIs("Scoped guidance"); len(got) != 2 {
		t.Fatalf("search: %v", got)
	}
	// A stored block that says nothing the database can parse is denied.
	if err := r.admin.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_items SET metadata=jsonb_set(metadata,'{lifecycle,serve_until}','"garbage"') WHERE workspace_id=$1 AND uri='kb://t/old'`, r.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/old", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("unreadable lifecycle block served: %v", err)
	}
	if _, err := r.reader().Get(ctx, r.ws, "kb://t/ws", ""); err != nil {
		t.Fatalf("a neighbour became unavailable: %v", err)
	}
	// A tree with a malformed scope is not indexed at all.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.md"), []byte(note("Bad", owned+"x-akf-scope: not a scope\n", "x")), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture := index.NewFixture(t, r.app)
	if err := fixture.Stage(ctx, r.ws, strings.Repeat("e", 40), dir); !errors.Is(err, index.ErrInvalidBundle) {
		t.Fatalf("malformed scope was indexed: %v", err)
	}
}

// 33-F: claims, conflicts and withdrawals of one workspace are invisible to
// another, by row-level security and by the store's own checks.
func Test33FCrossWorkspaceIsolation(t *testing.T) {
	a := newRig(t, testPolicy(t))
	a.install(conflictingTree())
	ctx := t.Context()
	if _, err := a.store().Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/other", Reason: "incident", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	list, _ := a.store().Conflicts(ctx, "", "", 10)
	if len(list) != 1 {
		t.Fatal("setup")
	}
	b := newRig(t, testPolicy(t))
	b.install(map[string]string{"other.md": note("Other", owned, "Other guidance.")})
	other := b.store()
	if got, err := other.Conflicts(ctx, "", "", 10); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	if err := other.Acknowledge(ctx, "conflict", list[0].ID, "ops"); !errors.Is(err, governance.ErrNotFound) {
		t.Fatalf("acknowledged another workspace's conflict: %v", err)
	}
	// Workspace A's withdrawal of the same URI does not deny B's item.
	if got := b.searchURIs("Other guidance"); len(got) != 1 {
		t.Fatalf("withdrawal leaked: %v", got)
	}
	for _, table := range []string{"knowledge_claims", "claim_conflicts", "knowledge_lifecycle_events", "knowledge_withdrawals", "review_tasks"} {
		if n := b.count(`SELECT count(*) FROM ` + table + ` WHERE workspace_id<>$1`); n != 0 {
			t.Errorf("%s: another workspace's rows are visible", table)
		}
	}
	// A read as workspace A's tenant that names B sees nothing.
	if err := a.app.WithWorkspace(ctx, b.ws, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1`, a.ws).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("rls allowed %d rows", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 33-F: a value shaped like a secret never reaches claims, conflicts, events or
// the gap.
func Test33FSecretValuesNeverReachStorage(t *testing.T) {
	pol := testPolicy(t)
	pol.Patterns = append(pol.Patterns, lifecycle.ClaimPattern{ID: "token", Predicate: "token", Pattern: "token is ([A-Za-z0-9_]+)"})
	if err := pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	r := newRig(t, pol)
	secret := "ghp_" + strings.Repeat("a", 36)
	r.install(map[string]string{
		"a.md": note("A", owned+"x-akf-entity: ledger\n", "The token is "+secret+"."),
		"b.md": note("B", owned+"x-akf-entity: ledger\n", "The token is other."),
	})
	res, err := r.store().Scan(t.Context())
	if err != nil || res.Stats.RejectedSecret != 1 || res.Seen != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, table := range []string{"knowledge_claims", "claim_conflicts", "knowledge_lifecycle_events", "review_tasks"} {
		if n := r.count(`SELECT count(*) FROM ` + table + ` t WHERE workspace_id=$1 AND t::text LIKE '%ghp_%'`); n != 0 {
			t.Errorf("%s holds a secret", table)
		}
	}
}

// 33-D: a private candidate read denies the unchanged withdrawn text and can
// read a changed text, so a remediation can be evaluated before it is promoted.
// Every other read is strict.
func Test33DCandidateReadsDenyOnlyTheUnchangedText(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{"bad.md": note("Bad guidance", owned, "Bad guidance says use the old topic.")})
	ctx := t.Context()
	if _, err := r.operator().Withdraw(ctx, governance.WithdrawRequest{URI: "kb://t/bad", Reason: "incident", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	var title, body string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT title, body FROM knowledge_items WHERE workspace_id=$1 AND uri='kb://t/bad'`, r.ws).Scan(&title, &body)
	})
	check := func(title, body string, strict bool) bool {
		var denied bool
		r.tx(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT knowledge_withdrawn($1,'kb://t/bad',$2,'',$3,$4)`, r.ws, title, body, strict).Scan(&denied)
		})
		return denied
	}
	if !check(title, body, false) || !check(title, body, true) {
		t.Fatal("the unchanged text was readable")
	}
	if check(title, body+" Now corrected.", false) {
		t.Fatal("a candidate with changed text could not be evaluated")
	}
	if !check(title, body+" Now corrected.", true) {
		t.Fatal("a strict read served changed text of a withdrawn URI")
	}
}

// 33-F: a truncated scan did not read every served item, so it never resolves
// a conflict between items it did not read as no longer present.
func Test33FTruncatedScanKeepsUnreadConflictsOpen(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(conflictingTree())
	ctx := t.Context()
	if res, err := r.store().Scan(ctx); err != nil || res.Opened != 1 || res.Truncated {
		t.Fatalf("full scan %+v %v", res, err)
	}
	// kb://t/contract and kb://t/other are read; kb://t/wiki is not.
	partial := r.store()
	partial.ScanLimit = 2
	res, err := partial.Scan(ctx)
	if err != nil || !res.Truncated || res.Items != 2 || res.Resolved != 0 {
		t.Fatalf("truncated scan %+v %v", res, err)
	}
	if n := r.count(`SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1 AND status='open'`); n != 1 {
		t.Fatalf("a conflict between unread items was resolved: open=%d", n)
	}
	// A full scan still resolves a conflict that is really gone.
	r.install(map[string]string{"contract.md": conflictingTree()["contract.md"]})
	if res, err := r.store().Scan(ctx); err != nil || res.Truncated || res.Resolved != 1 {
		t.Fatalf("full scan after the conflict left %+v %v", res, err)
	}
}

// 33-C: a truncated schedule never closes a review task as item-removed for an
// item it did not read.
func Test33CTruncatedScheduleKeepsUnreadTasksOpen(t *testing.T) {
	r := newRig(t, testPolicy(t))
	r.install(map[string]string{
		"far.md":  note("Far", owned+"x-akf-review-due: 2026-12-01\n", "Far due."),
		"soon.md": note("Soon", owned+"x-akf-review-due: 2026-06-10\n", "Soon due."),
	})
	ctx := t.Context()
	if res, err := r.store().Schedule(ctx); err != nil || res.TasksOpened != 1 || res.Truncated {
		t.Fatalf("%+v %v", res, err)
	}
	partial := r.store()
	partial.ScanLimit = 1 // reads kb://t/far only
	res, err := partial.Schedule(ctx)
	if err != nil || !res.Truncated || res.TasksClosed != 0 {
		t.Fatalf("truncated schedule %+v %v", res, err)
	}
	if n := r.count(`SELECT count(*) FROM review_tasks WHERE workspace_id=$1 AND kind='review-due' AND state<>'closed'`); n != 1 {
		t.Fatalf("an unread item's task was closed: open=%d", n)
	}
}
