package feedback_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

func withKey(k string) func(*feedback.Submission) {
	return func(s *feedback.Submission) { s.SourceEventID = k }
}

func withHints(h feedback.Hints) func(*feedback.Submission) {
	return func(s *feedback.Submission) { s.Hints = h }
}

func withRun(run string) func(*feedback.Submission) {
	return func(s *feedback.Submission) { s.RunID = run }
}

// 29-A: a replay yields one row, a reused key with other content conflicts, and
// the key belongs to the actor.
func Test29ASubmitIsIdempotentPerActorAndKey(t *testing.T) {
	r := newRig(t)
	const uri = "kb://fixture/a"
	first := r.submit("agent-a", uri, durable, withKey("evt-1"))
	again := r.submit("agent-a", uri, durable, withKey("evt-1"))
	if first.ID != again.ID || !again.Duplicate || first.Duplicate {
		t.Fatalf("replay: %+v %+v", first, again)
	}
	if _, err := r.submitErr("agent-a", uri, durable+" And more.", withKey("evt-1")); !errors.Is(err, feedback.ErrConflict) {
		t.Fatalf("reused key with other content: %v", err)
	}
	other := r.submit("agent-b", uri, durable, withKey("evt-1"))
	if other.ID == first.ID {
		t.Fatal("an idempotency key leaked across actors")
	}
	a, b := r.submit("agent-a", uri, durable), r.submit("agent-a", uri, durable)
	if a.ID == b.ID {
		t.Fatal("legacy submissions without a key must not be de-duplicated")
	}
	if n := r.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1`, r.ws); n != 4 {
		t.Fatalf("rows = %d", n)
	}
}

// 29-A: relevance is exact, unrelated feedback stays available and nothing is
// marked consumed.
func Test29ARelevantFeedbackIsScopedAndNothingIsConsumed(t *testing.T) {
	r := newRig(t)
	fa := r.submit("agent-a", "kb://fixture/a", durable)
	fb := r.submit("agent-b", "kb://fixture/b", "The refund procedure is outdated: the approval step must come first.")
	fu := r.submit("agent-a", "kb://fixture/unrelated", durable)
	pref := r.submit("agent-a", "kb://fixture/a", "I prefer short answers.")
	task := r.submit("agent-a", "kb://fixture/a", "For this task only, use the sandbox instead of production.")
	r.exec(`UPDATE workspaces SET published_sha='rel00002' WHERE id=$1`, r.ws)
	other, err := r.store.Submit(context.Background(), feedback.Submission{WorkspaceID: r.ws, Principal: r.agent("agent-a"), Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/a", Revision: "rel00002", Observation: durable + " Again."})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(r.relevant([]string{"kb://fixture/a"}, nil)); len(got) != 1 || got[0] != fa.ID {
		t.Fatalf("a: %v, want only %s (not the preference, the task note or another release)", got, fa.ID)
	}
	if got := ids(r.relevant([]string{"kb://fixture/b"}, nil)); len(got) != 1 || got[0] != fb.ID {
		t.Fatalf("b: %v", got)
	}
	if got := r.relevant([]string{"kb://fixture/none"}, nil); len(got) != 0 {
		t.Fatalf("no refs matched but %d returned", len(got))
	}
	for _, id := range []string{fu.ID, pref.ID, task.ID, other.ID} {
		if r.get(id).Class.Status == feedback.StatusDismissed {
			t.Fatalf("%s was consumed or dismissed by a read", id)
		}
	}
	if n := r.count(`SELECT count(*) FROM feedback WHERE workspace_id=$1 AND consumed_at IS NOT NULL`, r.ws); n != 0 {
		t.Fatalf("%d rows were marked consumed: there is no global consumed marker for new processing", n)
	}
	if got := ids(r.relevant([]string{"kb://fixture/unrelated"}, nil)); len(got) != 1 || got[0] != fu.ID {
		t.Fatalf("unrelated feedback is no longer available: %v", got)
	}
}

func Test29ARelevantFeedbackIsStableAndBounded(t *testing.T) {
	r := newRig(t)
	var want []string
	for i := range 25 {
		r.clk.add(time.Second)
		want = append(want, r.submit("agent-a", "kb://fixture/many", fmt.Sprintf("%s Variant %d.", durable, i)).ID)
	}
	first, second := ids(r.relevant([]string{"kb://fixture/many"}, nil)), ids(r.relevant([]string{"kb://fixture/many"}, nil))
	if len(first) != feedback.MaxRelevant || strings.Join(first, ",") != strings.Join(second, ",") {
		t.Fatalf("not stable or not bounded: %d", len(first))
	}
	if strings.Join(first, ",") != strings.Join(want[:feedback.MaxRelevant], ",") {
		t.Fatal("order is not (created_at, id)")
	}
}

func Test29ADismissedAndRunOwnershipRules(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	mine := r.submit("agent-a", "kb://fixture/other-doc", durable, withRun("run-mine"))
	r.exec(`INSERT INTO experience_run_summaries(workspace_id,run_id,actor_id,reducer_version,created_at,updated_at,expires_at,status,complete,outcome,
		outcome_source,reported_outcome,agent_version,model,tool_config_version,active_revision,first_occurred_at,last_occurred_at,first_received_at,last_received_at,
		event_count,tool_calls,tool_failures,corrections,knowledge_retrieved,knowledge_used,input_tokens,output_tokens,completion_conflict,start_conflict,sequence_conflicts)
		VALUES($1,'run-mine','agent-a',1,now(),now(),now()+interval '1 day','completed',true,'failure','agent_reported','failure','','','','',now(),now(),now(),now(),
		1,0,0,0,0,0,0,0,false,false,0)`, r.ws)
	if got := ids(r.relevant([]string{"kb://fixture/a"}, []string{"run-mine"})); len(got) != 1 || got[0] != mine.ID {
		t.Fatalf("a durable correction from a run the actor owns should be relevant to the gap's run: %v", got)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, []string{"run-unrelated"}); len(got) != 0 {
		t.Fatalf("a different run matched: %d", len(got))
	}
	if _, err := r.store.Dismiss(ctx, r.reviewer("rev-1"), mine.ID, "not-actionable", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, []string{"run-mine"}); len(got) != 0 {
		t.Fatal("dismissed feedback was offered")
	}
}

func proposalLinks(r *rig, proposal string) map[string]feedback.Disposition {
	r.t.Helper()
	links, err := r.store.LinksOfProposal(context.Background(), r.ws, proposal)
	if err != nil {
		r.t.Fatal(err)
	}
	out := map[string]feedback.Disposition{}
	for _, l := range links {
		out[l.FeedbackID] = l.Disposition
	}
	return out
}

// 29-A: links are per proposal, a retry yields one link, and feedback the
// proposal did not use keeps its status.
func Test29ALinkingIsIdempotentAndLeavesUnrelatedFeedback(t *testing.T) {
	r := newRig(t)
	fa := r.submit("agent-a", "kb://fixture/a", durable)
	fb := r.submit("agent-b", "kb://fixture/b", durable+" B.")
	fu := r.submit("agent-a", "kb://fixture/u", durable+" U.")
	p1, p2 := r.proposal(), r.proposal()
	in := feedback.LinkInput{ProposalID: p1, Offered: []string{fa.ID}, Cited: []string{fa.ID}, AffectedPaths: []string{"a.md"}, EvidenceDigests: []string{"sha256:e1"}}
	if res := r.link(in); res.Cited != 1 {
		t.Fatalf("first link: %+v", res)
	}
	if res := r.link(in); res.Cited != 0 || res.Duplicate != 0 {
		t.Fatalf("a retry added a link: %+v", res)
	}
	if got := proposalLinks(r, p1); len(got) != 1 || got[fa.ID] != feedback.DispositionCited {
		t.Fatalf("p1 links: %v", got)
	}
	r.link(feedback.LinkInput{ProposalID: p2, Offered: []string{fb.ID}, Cited: []string{fb.ID}, AffectedPaths: []string{"b.md"}})
	if got := proposalLinks(r, p2); len(got) != 1 || got[fb.ID] != feedback.DispositionCited {
		t.Fatalf("p2 links: %v", got)
	}
	if r.get(fa.ID).Class.Status != feedback.StatusLinked || r.get(fb.ID).Class.Status != feedback.StatusLinked {
		t.Fatal("cited feedback is not linked")
	}
	if r.get(fu.ID).Class.Status != feedback.StatusClassified {
		t.Fatalf("unrelated feedback changed status to %s", r.get(fu.ID).Class.Status)
	}
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE workspace_id=$1`, r.ws); n != 2 {
		t.Fatalf("link rows = %d", n)
	}
	if v := r.get(fa.ID); v.Class.Version == "" || len(v.Links) != 1 {
		t.Fatalf("record links: %+v", v.Links)
	}
}

// 29-A: two proposals that cite the same observation concurrently. Overlapping
// affected paths yield one cited link and one duplicate. Distinct paths yield
// two legitimate proposals.
func Test29AConcurrentProposalsAreSerialisedPerFeedback(t *testing.T) {
	r := newRig(t)
	race := func(f feedback.Ack, pathA, pathB string) (map[string]feedback.Disposition, map[string]feedback.Disposition) {
		p1, p2 := r.proposal(), r.proposal()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, c := range []struct{ p, path string }{{p1, pathA}, {p2, pathB}} {
			wg.Go(func() {
				<-start
				if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
					_, err := r.store.LinkProposalTx(ctx, tx, r.ws, feedback.LinkInput{ProposalID: c.p, Offered: []string{f.ID}, Cited: []string{f.ID}, AffectedPaths: []string{c.path}})
					return err
				}); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		return proposalLinks(r, p1), proposalLinks(r, p2)
	}
	same := r.submit("agent-a", "kb://fixture/same", durable)
	l1, l2 := race(same, "x.md", "x.md")
	cited := 0
	for _, l := range []map[string]feedback.Disposition{l1, l2} {
		if l[same.ID] == feedback.DispositionCited {
			cited++
		}
	}
	if cited != 1 || len(l1) != 1 || len(l2) != 1 {
		t.Fatalf("same paths: %v %v, want exactly one cited", l1, l2)
	}
	distinct := r.submit("agent-a", "kb://fixture/distinct", durable+" D.")
	d1, d2 := race(distinct, "x.md", "y.md")
	if d1[distinct.ID] != feedback.DispositionCited || d2[distinct.ID] != feedback.DispositionCited {
		t.Fatalf("distinct affected knowledge should allow both proposals: %v %v", d1, d2)
	}
}

// 29-B: an expired exception is never offered, never linked and never reaches a
// pull request, and a durable correction stops being learnable when it expires.
func Test29BExpiredFeedbackIsNeverUsed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	exception := r.submit("agent-a", "kb://fixture/a", "As a workaround for now the transfer limit is waived.",
		withHints(feedback.Hints{ValidUntil: base.Add(time.Hour).Format(time.RFC3339)}))
	if rec := r.get(exception.ID); rec.Class.Kind != feedback.KindTemporaryException || rec.Class.ValidUntil == nil || rec.Class.Status != feedback.StatusClassified {
		t.Fatalf("exception: %+v", rec.Class)
	}
	noExpiry := r.submit("agent-a", "kb://fixture/a", "As a workaround for now the transfer limit is waived entirely.")
	if rec := r.get(noExpiry.ID); rec.Class.Status != feedback.StatusNew || rec.Class.ValidUntil != nil {
		t.Fatalf("an exception without an expiry must stay queued: %+v", rec.Class)
	}
	reviewed := r.submit("agent-a", "kb://fixture/a", durable)
	until := base.Add(2 * time.Hour)
	if _, err := r.store.Decide(ctx, r.reviewer("rev-1"), reviewed.ID, feedback.Decision{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace,
		ValidUntil: &until, ReasonCode: "time-boxed"}); err != nil {
		t.Fatal(err)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, nil); len(got) != 1 || got[0].ID != reviewed.ID {
		t.Fatalf("only the unexpired durable correction is offered: %v", ids(got))
	}
	proposal := r.proposal()
	r.link(feedback.LinkInput{ProposalID: proposal, Offered: []string{reviewed.ID}, Cited: []string{reviewed.ID}, AffectedPaths: []string{"a.md"}})
	gate := func() error {
		return r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error { return r.store.GateTx(ctx, tx, r.ws, proposal) })
	}
	if err := gate(); err != nil {
		t.Fatalf("gate before expiry: %v", err)
	}
	r.clk.add(3 * time.Hour)
	if got := r.relevant([]string{"kb://fixture/a"}, nil); len(got) != 0 {
		t.Fatalf("expired feedback was offered before any sweep ran: %v", ids(got))
	}
	if err := gate(); !errors.Is(err, feedback.ErrStaleFeedback) {
		t.Fatalf("an expired cited observation passed the pull-request gate: %v", err)
	}
	if n, err := r.store.ExpireDue(ctx, r.ws); err != nil || n < 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	for _, id := range []string{exception.ID, reviewed.ID} {
		if st := r.get(id).Class.Status; st != feedback.StatusExpired {
			t.Fatalf("%s status = %s, want expired", id, st)
		}
	}
	if n := r.count(`SELECT count(*) FROM feedback_current WHERE workspace_id=$1 AND kind='temporary-exception' AND status IN ('classified','linked') AND valid_until IS NULL`, r.ws); n != 0 {
		t.Fatalf("%d exceptions are usable without an expiry", n)
	}
}

// The database refuses a usable temporary exception with no expiry, a reviewer
// row with no reviewer, and source-backed without evidence, whatever the code does.
func Test29BDatabaseRefusesUnsafeClassifications(t *testing.T) {
	r := newRig(t)
	ack := r.submit("agent-a", "kb://fixture/a", durable)
	insert := func(kind, status, authority, classifier, decidedBy, reason, digest string) error {
		return r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO feedback_classifications(workspace_id,feedback_id,seq,kind,scope,scope_id,valid_from,authority,confidence_reason,status,classifier,
				classifier_version,decided_by,reason_code,evidence_digest) VALUES($1,$2,9,$3,'actor','agent-a',now(),$4,'x',$5,$6,'v1',NULLIF($7,''),$8,$9)`,
				r.ws, ack.ID, kind, authority, status, classifier, decidedBy, reason, digest)
			return err
		})
	}
	cases := []struct {
		name string
		err  error
	}{
		{"exception-without-expiry", insert("temporary-exception", "classified", "unverified", "deterministic", "", "", "")},
		{"attested-without-reviewer", insert("domain-correction", "classified", "reviewer-attested", "deterministic", "", "", "")},
		{"reviewer-without-reason", insert("domain-correction", "classified", "unverified", "reviewer", "rev-1", "", "")},
		{"source-backed-without-evidence", insert("domain-correction", "classified", "source-backed", "evidence-validator", "", "", "")},
	}
	for _, c := range cases {
		if c.err == nil || !strings.Contains(c.err.Error(), "check constraint") {
			t.Errorf("%s was not refused by a check constraint: %v", c.name, c.err)
		}
	}
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE feedback_classifications SET kind='unknown' WHERE workspace_id=$1`, r.ws)
		return err
	}); err == nil {
		t.Error("classifications must be append-only even for the installer")
	}
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE feedback SET observation='changed', knowledge_uri='kb://x/y' WHERE workspace_id=$1`, r.ws)
		return err
	}); err == nil {
		t.Error("an observation must be immutable")
	}
	// The runtime role may not rewrite or delete classifications at all.
	for _, q := range []string{`UPDATE feedback_classifications SET kind='unknown'`, `DELETE FROM feedback_classifications`, `UPDATE feedback SET knowledge_uri='kb://x/y'`} {
		if err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, q)
			return err
		}); err == nil {
			t.Errorf("the runtime role ran %q", q)
		}
	}
}

// 29-B/29-C: reviewer rules.
func Test29BReviewerDecisionRules(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	team := r.submit("agent-a", "kb://fixture/a", durable, withHints(feedback.Hints{Scope: "team", ScopeID: "payments"}))
	if rec := r.get(team.ID); rec.Class.Scope != feedback.ScopeTeam || rec.Class.Learnable(r.clk.now()) {
		t.Fatalf("team scope must be metadata only: %+v", rec.Class)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, nil); len(got) != 0 {
		t.Fatal("team-scoped content entered the workspace-wide offer")
	}
	// Widening team to workspace needs the explicit approval code.
	if _, err := r.store.Decide(ctx, r.reviewer("rev-1"), team.ID, feedback.Decision{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace, ReasonCode: "looks-fine"}); err == nil {
		t.Fatal("team content widened without the shareable approval")
	}
	rec, err := r.store.Decide(ctx, r.reviewer("rev-1"), team.ID, feedback.Decision{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace,
		ReasonCode: feedback.ReasonWorkspaceShareable, Attest: true})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Class.Authority != feedback.AuthorityReviewerAttested || rec.Class.DecidedBy != "rev-1" || rec.Class.Classifier != feedback.ClassifierReviewer || rec.Class.Seq != 2 {
		t.Fatalf("attestation: %+v", rec.Class)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, nil); len(got) != 1 {
		t.Fatalf("approved shareable content should be offered, got %d", len(got))
	}
	// An attestation on local content does not make it learnable. No blanket upgrade.
	pref := r.submit("agent-a", "kb://fixture/a", "I prefer short answers.")
	if rec, err = r.store.Decide(ctx, r.reviewer("rev-1"), pref.ID, feedback.Decision{Kind: feedback.KindUserPreference, Scope: feedback.ScopeActor, Attest: true, ReasonCode: "confirmed"}); err != nil {
		t.Fatal(err)
	}
	if rec.Class.Authority != feedback.AuthorityReviewerAttested || rec.Class.Learnable(r.clk.now()) {
		t.Fatalf("an attested preference became learnable: %+v", rec.Class)
	}
	// A changed meaning voids the attestation.
	if rec, err = r.store.Decide(ctx, r.reviewer("rev-1"), pref.ID, feedback.Decision{Kind: feedback.KindTaskContext, Scope: feedback.ScopeTask, ScopeID: "run-9", ReasonCode: "reclassified"}); err != nil {
		t.Fatal(err)
	}
	if rec.Class.Authority != feedback.AuthorityUnverified {
		t.Fatalf("authority survived a change of meaning: %s", rec.Class.Authority)
	}
	// A temporary exception needs an expiry and a named owner.
	exc := r.submit("agent-a", "kb://fixture/b", "Thanks, that was interesting.")
	until := r.clk.now().Add(24 * time.Hour)
	for _, d := range []feedback.Decision{
		{Kind: feedback.KindTemporaryException, Scope: feedback.ScopeActor, ReasonCode: "exception"},
		{Kind: feedback.KindTemporaryException, Scope: feedback.ScopeActor, ValidUntil: &until, ReasonCode: "exception"},
	} {
		if _, err := r.store.Decide(ctx, r.reviewer("rev-1"), exc.ID, d); err == nil {
			t.Fatalf("an exception without expiry or owner was accepted: %+v", d)
		}
	}
	if _, err := r.store.Decide(ctx, r.reviewer("rev-1"), exc.ID, feedback.Decision{Kind: feedback.KindTemporaryException, Scope: feedback.ScopeActor, ValidUntil: &until,
		PolicyOwner: "policy-team", ReasonCode: "exception"}); err != nil {
		t.Fatal(err)
	}
	// There is no default reviewer and the role is not enough.
	for _, who := range []feedback.Reviewer{{WorkspaceID: r.ws, Role: auth.RoleReviewer}, {WorkspaceID: r.ws, ActorID: "agent-a", Role: auth.RoleAgent},
		{WorkspaceID: r.ws, ActorID: "detector", Role: auth.RoleReviewer}, {ActorID: "rev-1", Role: auth.RoleReviewer}} {
		if _, err := r.store.Decide(ctx, who, exc.ID, feedback.Decision{Kind: feedback.KindUnknown, Scope: feedback.ScopeTask, ScopeID: "x", ReasonCode: "nope"}); !errors.Is(err, feedback.ErrForbidden) {
			t.Fatalf("reviewer %+v: %v", who, err)
		}
	}
	if _, err := r.store.Decide(ctx, r.reviewer("rev-1"), "00000000-0000-0000-0000-000000000000", feedback.Decision{Kind: feedback.KindUnknown, Scope: feedback.ScopeTask, ScopeID: "x", ReasonCode: "nope"}); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("missing feedback: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='feedback-classified'`, r.ws); n < 3 {
		t.Fatalf("reviewer decisions were not audited: %d", n)
	}
}

// 29-C: identity, role, release and run ownership come from the server.
func Test29CSubmissionIdentityAndReleaseAreServerDecided(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ack := r.submit("agent-a", "kb://fixture/a", durable)
	if got := r.text(`SELECT actor_id||'/'||actor_role||'/'||channel FROM feedback WHERE id::text=$1`, ack.ID); got != "agent-a/agent/mcp" {
		t.Fatalf("stored identity = %s", got)
	}
	// A principal with no stable actor is stored as unknown, never as another actor.
	anon, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent}, Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/a", Revision: release, Observation: durable + " Anonymous."})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.text(`SELECT actor_id FROM feedback WHERE id::text=$1`, anon.ID); got != "unknown" {
		t.Fatalf("actor = %s", got)
	}
	if _, err := r.store.Acknowledge(ctx, r.ws, "unknown", anon.ID); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("an unknown owner read an acknowledgement: %v", err)
	}
	bad := []struct {
		name string
		opt  func(*feedback.Submission)
		code string
	}{
		{"unpublished-release", func(s *feedback.Submission) { s.Revision = "deadbeef1" }, feedback.CodeUnknownRelease},
		{"staged-candidate", func(s *feedback.Submission) { s.Revision = "candidate:11111111-1111-1111-1111-111111111111" }, feedback.CodeUnknownRelease},
		{"bad-uri", func(s *feedback.Submission) { s.KnowledgeURI = "https://evil.example/x" }, feedback.CodeInvalidURI},
		{"bad-run", func(s *feedback.Submission) { s.RunID = "../etc" }, feedback.CodeInvalidRun},
		{"bad-event-id", func(s *feedback.Submission) { s.SourceEventID = "a b" }, feedback.CodeInvalidEventID},
		{"empty", func(s *feedback.Submission) { s.Observation = "   " }, feedback.CodeEmpty},
		{"too-long", func(s *feedback.Submission) { s.Observation = strings.Repeat("a", feedback.MaxObservationBytes+1) }, feedback.CodeTooLong},
		{"bad-hint", func(s *feedback.Submission) { s.Hints.ScopeID = "x y z" }, feedback.CodeInvalidHint},
	}
	for _, tc := range bad {
		_, err := r.submitErr("agent-a", "kb://fixture/a", durable, tc.opt)
		var in *feedback.InputError
		if !errors.As(err, &in) || in.Code != tc.code {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.code)
		}
	}
	// A run another actor owns cannot be claimed.
	r.exec(`INSERT INTO experience_run_summaries(workspace_id,run_id,actor_id,reducer_version,created_at,updated_at,expires_at,status,complete,outcome,
		outcome_source,reported_outcome,agent_version,model,tool_config_version,active_revision,knowledge_revisions,first_occurred_at,last_occurred_at,first_received_at,last_received_at,
		event_count,tool_calls,tool_failures,corrections,knowledge_retrieved,knowledge_used,input_tokens,output_tokens,completion_conflict,start_conflict,sequence_conflicts)
		VALUES($1,'run-of-b','agent-b',1,now(),now(),now()+interval '1 day','completed',true,'failure','agent_reported','failure','','','','','{abc1234}',now(),now(),now(),now(),
		1,0,0,0,0,0,0,0,false,false,0)`, r.ws)
	if _, err := r.submitErr("agent-a", "kb://fixture/a", durable, withRun("run-of-b")); !isCode(err, feedback.CodeRunNotOwned) {
		t.Fatalf("claimed another actor's run: %v", err)
	}
	if _, err := r.submitErr("agent-b", "kb://fixture/a", durable, withRun("run-of-b")); err != nil {
		t.Fatalf("the owner's own run: %v", err)
	}
	// A release the owner's own run recorded is acceptable. Another actor's is not.
	observed := func(actor string) error {
		_, err := r.submitErr(actor, "kb://fixture/a", durable+" Observed.", withRun("run-of-b"), func(s *feedback.Submission) { s.Revision = "abc1234" })
		return err
	}
	if err := observed("agent-b"); err != nil {
		t.Fatalf("release observed by the owner's run: %v", err)
	}
	if err := observed("agent-a"); err == nil {
		t.Fatal("a release recorded by another actor's run was accepted")
	}
	// Only agent, curator and reviewer principals submit.
	if _, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: r.ws, Role: "operator", ActorID: "x"}, Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/a", Revision: release, Observation: durable}); !errors.Is(err, feedback.ErrForbidden) {
		t.Fatalf("unknown role: %v", err)
	}
	if _, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: auth.Principal{WorkspaceID: "other-ws", Role: auth.RoleAgent, ActorID: "x"}, Channel: feedback.ChannelMCP,
		KnowledgeURI: "kb://fixture/a", Revision: release, Observation: durable}); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("a credential of another workspace: %v", err)
	}
	if _, err := r.store.Submit(ctx, feedback.Submission{WorkspaceID: r.ws, Principal: r.agent("agent-a"), Channel: feedback.ChannelPRDiff,
		KnowledgeURI: "kb://fixture/a", Revision: release, Observation: durable}); !errors.Is(err, feedback.ErrForbidden) {
		t.Fatalf("a client claimed a server-only channel: %v", err)
	}
	// Hints cannot set authority: nothing stored is anything but unverified.
	if n := r.count(`SELECT count(*) FROM feedback_current WHERE workspace_id=$1 AND authority<>'unverified'`, r.ws); n != 0 {
		t.Fatalf("%d submissions have raised authority", n)
	}
}

func isCode(err error, code string) bool {
	var in *feedback.InputError
	return errors.As(err, &in) && in.Code == code
}

// 29-C: nothing crosses a workspace or an actor boundary.
func Test29CCrossWorkspaceAndActorAreIsolated(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ack := r.submit("agent-a", "kb://fixture/a", durable)
	other := "fb-other-" + strings.TrimPrefix(r.ws, "fb-")
	if err := r.admin.CreateWorkspace(ctx, workspaceFixture(other)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Get(ctx, other, ack.ID); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("cross-workspace get: %v", err)
	}
	if recs, err := r.store.List(ctx, other, feedback.Filter{}, experience.Cursor{}, 100); err != nil || len(recs) != 0 {
		t.Fatalf("cross-workspace list: %d %v", len(recs), err)
	}
	if got, err := r.store.ListRelevantFeedback(ctx, other, "", feedback.Workspace(other), []string{"kb://fixture/a"}, nil, release); err != nil || len(got) != 0 {
		t.Fatalf("cross-workspace relevance: %d %v", len(got), err)
	}
	if _, err := r.store.Decide(ctx, feedback.Reviewer{WorkspaceID: other, ActorID: "rev-1", Role: auth.RoleReviewer}, ack.ID, feedback.Decision{Kind: feedback.KindUnknown,
		Scope: feedback.ScopeTask, ScopeID: "x", ReasonCode: "nope"}); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("cross-workspace decision: %v", err)
	}
	if _, err := r.store.Dismiss(ctx, feedback.Reviewer{WorkspaceID: other, ActorID: "rev-1", Role: auth.RoleReviewer}, ack.ID, "nope-nope", ""); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("cross-workspace dismissal: %v", err)
	}
	// A foreign workspace cannot link its proposal to this workspace's feedback.
	if err := r.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		res, err := r.store.LinkProposalTx(ctx, tx, other, feedback.LinkInput{ProposalID: r.proposal(), Offered: []string{ack.ID}, Cited: []string{ack.ID}})
		if err == nil && res.Cited != 0 {
			t.Errorf("a foreign workspace linked feedback: %+v", res)
		}
		return nil
	}); err != nil {
		t.Logf("foreign link refused: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM proposal_feedback_links WHERE feedback_id::text=$1`, ack.ID); n != 0 {
		t.Fatalf("%d links across workspaces", n)
	}
	// Under the runtime role the other workspace sees no row at all.
	if err := r.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM feedback)+(SELECT count(*) FROM feedback_classifications)+(SELECT count(*) FROM proposal_feedback_links)`).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			t.Errorf("row-level security leaked %d rows", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An agent reads only its own acknowledgement.
	if got, err := r.store.Acknowledge(ctx, r.ws, "agent-a", ack.ID); err != nil || got.ID != ack.ID {
		t.Fatalf("own acknowledgement: %+v %v", got, err)
	}
	if _, err := r.store.Acknowledge(ctx, r.ws, "agent-b", ack.ID); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("another actor read an acknowledgement: %v", err)
	}
	if _, err := r.store.Acknowledge(ctx, other, "agent-a", ack.ID); !errors.Is(err, feedback.ErrNotFound) {
		t.Fatalf("another workspace read an acknowledgement: %v", err)
	}
}

func workspaceFixture(id string) postgres.Workspace {
	return postgres.Workspace{ID: id, DisplayName: id, KnowledgeRepo: "fixture/knowledge", PublishedSHA: release}
}
