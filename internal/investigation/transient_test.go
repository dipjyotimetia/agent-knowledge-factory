package investigation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/jackc/pgx/v5"
)

func (f *recoveryFixture) gapState(id string) string {
	f.t.Helper()
	var state string
	if err := f.admin.WithWorkspace(context.Background(), f.store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state FROM gap_reports WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, id).Scan(&state)
	}); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f *recoveryFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.WithWorkspace(context.Background(), f.store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *recoveryFixture) start(gap string) Input {
	f.t.Helper()
	if _, err := f.store.Enqueue(f.t.Context(), gap); err != nil {
		f.t.Fatal(err)
	}
	starts, err := f.store.Starts(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, in := range starts {
		if in.GapID == gap {
			return in
		}
	}
	f.t.Fatalf("gap %s was not started", gap)
	return Input{}
}

// An infrastructure failure that outlasts a step's retries ends the attempt
// but does not fail the gap: it returns to triaged and the drain offers it
// again after the retry delay. A deterministic failure still fails the gap.
func TestTransientEndReturnsTheGapToTheDrain(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := t.Context()
	gap := f.gap("transient")
	in := f.start(gap)
	f.exec(`UPDATE gap_reports SET state='investigating' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, gap)
	if err := f.store.EndTransient(ctx, in); err != nil {
		t.Fatal(err)
	}
	if state, result := f.attempt(in.AttemptID); state != StateFailed || result != ResultFailedTransient {
		t.Fatalf("attempt %s %s", state, result)
	}
	if state := f.gapState(gap); state != "triaged" {
		t.Fatalf("gap %s after an infrastructure failure", state)
	}
	if f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND ended_at IS NOT NULL`, f.store.Workspace, in.AttemptID) != 1 {
		t.Fatal("ended_at not set")
	}
	f.exec(`UPDATE investigation_attempts SET ended_at=ended_at-interval '2 hours' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID)
	ids, err := f.store.Page(ctx, "")
	if err != nil || !slices.Contains(ids, gap) {
		t.Fatalf("a transient failure was not offered again: %v %v", ids, err)
	}
	if _, err := f.store.Enqueue(ctx, gap); err != nil {
		t.Fatalf("a transient failure is terminal: %v", err)
	}

	verdict := f.gap("verdict")
	in = f.start(verdict)
	f.exec(`UPDATE gap_reports SET state='investigating' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, verdict)
	if err := f.store.End(ctx, in, StateFailed); err != nil {
		t.Fatal(err)
	}
	if state := f.gapState(verdict); state != "failed" {
		t.Fatalf("gap %s after a deterministic failure", state)
	}
}

// After BreakerFailures infrastructure failures in a row no queued attempt
// is promoted until the window passes, so one outage cannot drain the queue.
func TestBreakerStopsPromotionAfterConsecutiveInfrastructureFailures(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := t.Context()
	for i := range BreakerFailures {
		in := f.start(f.gap("outage-" + string(rune('a'+i))))
		if err := f.store.EndTransient(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	waiting := f.gap("waiting")
	if _, err := f.store.Enqueue(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Starts(ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state='queued'`, f.store.Workspace, waiting) != 1 {
		t.Fatal("a queued attempt was promoted while the breaker was open")
	}
	f.exec(`UPDATE investigation_attempts SET ended_at=ended_at-interval '1 hour' WHERE workspace_id=$1 AND ended_at IS NOT NULL`, f.store.Workspace)
	if _, err := f.store.Starts(ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state='running'`, f.store.Workspace, waiting) != 1 {
		t.Fatal("the breaker did not close after its window")
	}
}

// A source that may not be shared is never fetched, and a document that
// cannot be stored is skipped. Both are audited, and the attempt keeps the
// evidence that is usable.
func TestEvidenceSkipsDeniedSourcesAndUnusableDocuments(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := t.Context()
	for _, id := range []string{"open", "closed"} {
		f.exec(`INSERT INTO source_connections(id,workspace_id,provider,scope,credential_ref,source_id,workspace_shareable)
            VALUES(gen_random_uuid(),$1,'github','{}','',$2,$3)`, f.store.Workspace, id, id == "open")
		f.exec(`INSERT INTO source_access_state(workspace_id,source_id,state,reason_code,proof,checked_at,expires_at,last_error_code,consecutive_failures,version,updated_at)
            VALUES($1,$2,'allow','ok','attestation',now(),now()+interval '1 hour','',0,1,now())`, f.store.Workspace, id)
	}
	in := f.start(f.gap("evidence"))
	doc := func(source, name, content string) curator.Evidence {
		ev := curator.Evidence{SourceID: source, ID: name + "@1", Location: "github://fixture/" + name, Revision: strings.Repeat("a", 40),
			Classification: "policy", Content: content}
		ev.Digest = curator.DigestOf(content)
		return ev
	}
	var asked []string
	evidence, err := f.store.Evidence(ctx, in, func(ctx context.Context, _ Input, check SourceCheck) ([]curator.Evidence, []Skip, error) {
		var out []curator.Evidence
		var skipped []Skip
		for _, source := range []string{"open", "closed"} {
			asked = append(asked, source)
			ok, reason, err := check(ctx, source)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				skipped = append(skipped, Skip{SourceID: source, Reason: "source-" + reason})
				continue
			}
			out = append(out, doc(source, "good.md", "Payments settle in two days."),
				doc(source, "nul.md", "bad\x00byte"), doc("", "huge.md", strings.Repeat("x", 1<<20+1)))
		}
		return out, skipped, nil
	})
	if err != nil {
		t.Fatalf("one bad source failed the attempt: %v", err)
	}
	if len(evidence) != 1 || evidence[0].SourceID != "open" {
		t.Fatalf("evidence %+v", evidence)
	}
	if len(asked) != 2 {
		t.Fatalf("asked %v", asked)
	}
	if n := f.count(`SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND (source_id='closed' OR location LIKE '%nul.md' OR location LIKE '%huge.md')`, f.store.Workspace); n != 0 {
		t.Fatalf("%d denied or unusable documents stored", n)
	}
	for _, reason := range []string{"source-not-shareable", "nul-byte", "oversize"} {
		if f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action=$2 AND object_id=$3 AND details->>'reason'=$4`,
			f.store.Workspace, AuditEvidenceSkipped, in.AttemptID, reason) != 1 {
			t.Fatalf("skip %s not audited", reason)
		}
	}
	// The source stops being shareable after its evidence was stored: the
	// evidence is left out on read and the attempt goes on.
	f.exec(`UPDATE source_connections SET workspace_shareable=false WHERE workspace_id=$1 AND source_id='open'`, f.store.Workspace)
	evidence, err = f.store.Evidence(ctx, in, nil)
	if err != nil || len(evidence) != 0 {
		t.Fatalf("revoked evidence read back %+v %v", evidence, err)
	}
}

// A reviewer's rejection is persisted with the real actor, role and reason in
// the request, once per proposal, and later steps read the same actor. A
// pending pull request can still be rejected; a merged one cannot.
func TestRecordDeclineIsAttributedAndDurable(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := t.Context()
	if _, _, err := f.store.RecordDecline(ctx, f.gap("none"), Decline{Actor: "alice", Role: "reviewer"}); !errors.Is(err, domain.ErrNoReview) {
		t.Fatalf("a gap with nothing in review: %v", err)
	}
	gap := f.gap("review")
	in := f.start(gap)
	f.exec(`INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision) VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update')`,
		in.AttemptID, f.store.Workspace, gap)
	f.exec(`UPDATE investigation_attempts SET state='review',proposal_id=$3,review_at=now() WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID, in.AttemptID)
	got, live, err := f.store.RecordDecline(ctx, gap, Decline{Actor: "alice", Role: "reviewer", Reason: "wrong limit", RequestID: "req-12345678"})
	if err != nil || !live || got != in {
		t.Fatalf("record %+v %t %v", got, live, err)
	}
	if _, _, err := f.store.RecordDecline(ctx, gap, Decline{Actor: "bob", Role: "reviewer"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action=$2 AND object_id=$3 AND actor='alice'
        AND request_id='req-12345678' AND details->>'reason'='wrong limit' AND details->>'role'='reviewer'`, f.store.Workspace, DeclineRequested, in.AttemptID); n != 1 {
		t.Fatalf("%d attributed decline records", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action=$2 AND object_id=$3`, f.store.Workspace, DeclineRequested, in.AttemptID); n != 1 {
		t.Fatalf("decline recorded %d times", n)
	}
	var actor string
	if err := f.admin.WithWorkspace(ctx, f.store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		actor, err = DeclineActor(ctx, tx, f.store.Workspace, in.AttemptID)
		return err
	}); err != nil || actor != "alice" {
		t.Fatalf("actor %q %v", actor, err)
	}
	// The attempt ends with its pull request pending: the rejection is still
	// recorded, and nothing needs waking.
	f.exec(`UPDATE investigation_attempts SET state='failed',result='pending-pr-failed' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID)
	if _, live, err := f.store.RecordDecline(ctx, gap, Decline{Actor: "alice", Role: "reviewer"}); err != nil || live {
		t.Fatalf("pending pull request: live=%t %v", live, err)
	}
	f.exec(`UPDATE proposals SET approval_status='merged' WHERE workspace_id=$1 AND id=$2`, f.store.Workspace, in.AttemptID)
	if _, _, err := f.store.RecordDecline(ctx, gap, Decline{Actor: "alice", Role: "reviewer"}); !errors.Is(err, domain.ErrReviewClosed) {
		t.Fatalf("merged proposal: %v", err)
	}
}

// An attempt whose release is behind the default branch is ended before its
// curator runs, audited with ended_at set, and replaced by an attempt that
// waits for the next release.
func TestDeferStaleBaseWaitsForTheNextRelease(t *testing.T) {
	f := newRecoveryFixture(t, 4)
	ctx := t.Context()
	gap := f.gap("stale")
	in := f.start(gap)
	lease, err := f.store.Acquire(ctx, in, "prepare", "digest")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeferStaleBase(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if state, result := f.attempt(in.AttemptID); state != StateFailed || result != "stale-base" {
		t.Fatalf("attempt %s %s", state, result)
	}
	if f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND id=$2 AND ended_at IS NOT NULL`, f.store.Workspace, in.AttemptID) != 1 ||
		f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='attempt-failed' AND object_id=$2 AND details->>'reason'='stale-base'`, f.store.Workspace, in.AttemptID) != 1 {
		t.Fatal("the stale-base end was not recorded like other ends")
	}
	if _, err := f.store.Starts(ctx); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state='queued'`, f.store.Workspace, gap) != 1 {
		t.Fatal("the replacement attempt did not wait for a new release")
	}
}
