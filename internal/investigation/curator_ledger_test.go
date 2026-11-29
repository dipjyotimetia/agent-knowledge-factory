package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type ledgerFixture struct {
	admin, app *postgres.DB
	ws         string
	store      Store
	in         Input
	ic         curator.InvestigationContext
	gaps       *gaps.Service
}

// newLedgerFixture creates one workspace with one running attempt.
func newLedgerFixture(t *testing.T) ledgerFixture {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ctx := context.Background()
	ws := "curator-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	store := Store{DB: app, Workspace: ws, PolicyVersion: "test"}
	base := uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,
            tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
            VALUES($1,$2,0,'',0,'base','tree','policy','dataset','evaluator','passed','fixture','[]')`, ws, base); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
            VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspaces SET active_release_id=$2,publication_hold=false WHERE id=$1`, ws, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	gapStore := gaps.NewService(app)
	g, err := gapStore.Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "run", TaskKind: "test", Category: domain.CategoryMissingProcedure,
		Summary: "Need a procedure", Observed: "Documentation missing", Expected: "Procedure", ClientEventID: "one"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Enqueue(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	starts, err := store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %v %v", starts, err)
	}
	in := starts[0]
	return ledgerFixture{admin: admin, app: app, ws: ws, store: store, in: in, gaps: gapStore,
		ic: curator.InvestigationContext{AttemptID: in.AttemptID, WorkspaceID: ws, BaseReleaseID: in.BaseReleaseID, GapID: in.GapID, PolicyVersion: in.PolicyVersion}}
}

func (f ledgerFixture) exec(t *testing.T, db *postgres.DB, query string, args ...any) error {
	t.Helper()
	return db.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, args...)
		return err
	})
}

// 28-D: the database holds the caps even when many workers race and even if
// application code is wrong.
func Test28DLedgerCapsHoldUnderConcurrencyAndInTheDatabase(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	ledger := f.store.CuratorLedger()
	now := time.Now().UTC()
	ic := f.ic
	ic.Budget = curator.Budget{MaxModelCalls: 4, MaxSourceFetches: 3, MaxToolSteps: 5, MaxTokens: 1000, MaxEvidenceBytes: 2048}
	st, err := ledger.Begin(ctx, ic, now)
	if err != nil || st.Limits.MaxModelCalls != 4 {
		t.Fatalf("begin: %+v %v", st, err)
	}
	// A restart with a different request cannot raise or reset the limits.
	other := ic
	other.Budget.MaxModelCalls = 16
	if again, err := ledger.Begin(ctx, other, now.Add(time.Hour)); err != nil || again.Limits.MaxModelCalls != 4 || !again.StartedAt.Equal(st.StartedAt) {
		t.Fatalf("limits were reset by a restart: %+v %v", again, err)
	}
	const workers = 16
	var wg sync.WaitGroup
	var ok, exhausted int
	var winners []string
	var mu sync.Mutex
	start := make(chan struct{})
	for i := range workers {
		wg.Go(func() {
			<-start
			key := "model:" + string(rune('a'+i))
			_, err := ledger.Reserve(ctx, ic, curator.Reservation{Key: key, ModelCalls: 1, Tokens: 10, Now: now})
			mu.Lock()
			defer mu.Unlock()
			switch reason, isExhausted := curator.IsExhausted(err); {
			case err == nil:
				ok++
				winners = append(winners, key)
			case isExhausted && reason == curator.ExhaustedModelCalls:
				exhausted++
			default:
				t.Errorf("reserve: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if ok != 4 || exhausted != workers-4 {
		t.Fatalf("ok=%d exhausted=%d: the call cap is 4", ok, exhausted)
	}
	// The same key is idempotent after a crash and charges nothing.
	for range 3 {
		if _, err := ledger.Reserve(ctx, ic, curator.Reservation{Key: winners[0], ModelCalls: 1, Now: now}); err != nil {
			t.Fatal(err)
		}
	}
	// Each dimension stops independently.
	for name, tc := range map[string]struct {
		res    curator.Reservation
		reason string
	}{
		"fetches": {curator.Reservation{Key: "f", SourceFetches: 4}, curator.ExhaustedSourceFetches},
		"steps":   {curator.Reservation{Key: "s", ToolSteps: 6}, curator.ExhaustedToolSteps},
		"tokens":  {curator.Reservation{Key: "t", Tokens: 1000}, curator.ExhaustedTokens},
		"bytes":   {curator.Reservation{Key: "b", EvidenceBytes: 4096}, curator.ExhaustedEvidenceBytes},
		"wall":    {curator.Reservation{Key: "w", ToolSteps: 1, Now: now.Add(time.Hour)}, curator.ExhaustedWall},
	} {
		if tc.res.Now.IsZero() {
			tc.res.Now = now
		}
		_, err := ledger.Reserve(ctx, ic, tc.res)
		if reason, isExhausted := curator.IsExhausted(err); !isExhausted || reason != tc.reason {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var calls, tokens int64
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT model_calls,tokens_committed FROM curator_budgets WHERE (workspace_id,attempt_id)=($1,$2)`, f.ws, f.in.AttemptID).Scan(&calls, &tokens)
	}); err != nil || calls != 4 || tokens != 40 {
		t.Fatalf("stored calls=%d tokens=%d %v", calls, tokens, err)
	}
	if _, err := ledger.Reserve(ctx, ic, curator.Reservation{Key: "tool:pre", ToolSteps: 1, Now: now}); err != nil {
		t.Fatal(err)
	}
	// Settlement is idempotent and may return tokens. Overage is sticky and
	// stops every later reservation.
	if st, err = ledger.Settle(ctx, ic, curator.Settlement{Key: winners[0], TokenDelta: -5}); err != nil || st.Used.Tokens != 35 {
		t.Fatalf("settle: %+v %v", st, err)
	}
	if st, err = ledger.Settle(ctx, ic, curator.Settlement{Key: winners[0], TokenDelta: -5}); err != nil || st.Used.Tokens != 35 {
		t.Fatalf("settle twice: %+v %v", st, err)
	}
	if _, err = ledger.Settle(ctx, ic, curator.Settlement{Key: winners[1], TokenDelta: 50, Overage: true}); err != nil {
		t.Fatal(err)
	}
	if _, err = ledger.Reserve(ctx, ic, curator.Reservation{Key: "tool:0", ToolSteps: 1, Now: now}); err == nil || !strings.Contains(err.Error(), curator.ExhaustedOverage) {
		t.Fatalf("a reservation after overage: %v", err)
	}
	// The database itself refuses to exceed a cap or to move a limit.
	for name, query := range map[string]string{
		"calls over the cap":   `UPDATE curator_budgets SET model_calls=model_calls+1 WHERE (workspace_id,attempt_id)=($1,$2)`,
		"counter decrease":     `UPDATE curator_budgets SET tool_steps=tool_steps-1 WHERE (workspace_id,attempt_id)=($1,$2) AND tool_steps>0`,
		"raised limit":         `UPDATE curator_budgets SET max_model_calls=8 WHERE (workspace_id,attempt_id)=($1,$2)`,
		"moved deadline":       `UPDATE curator_budgets SET deadline_at=deadline_at+interval '1 hour' WHERE (workspace_id,attempt_id)=($1,$2)`,
		"cleared overage":      `UPDATE curator_budgets SET token_overage=false WHERE (workspace_id,attempt_id)=($1,$2)`,
		"fetches over the cap": `UPDATE curator_budgets SET source_fetches=100 WHERE (workspace_id,attempt_id)=($1,$2)`,
		"bytes over the cap":   `UPDATE curator_budgets SET evidence_bytes=9999999 WHERE (workspace_id,attempt_id)=($1,$2)`,
	} {
		if err := f.exec(t, f.app, query, f.ws, f.in.AttemptID); err == nil {
			t.Errorf("the database allowed: %s", name)
		}
	}
	// Another workspace's ledger refuses this attempt outright.
	foreign := CuratorLedger{Store: Store{DB: f.app, Workspace: "someone-else", PolicyVersion: "test"}}
	if _, err := foreign.Begin(ctx, ic, now); !errors.Is(err, ErrMismatch) {
		t.Fatalf("foreign workspace: %v", err)
	}
}

// 28-G: actions are immutable, rows are workspace-scoped, and a decision is
// recorded once with a content-free audit event.
func Test28GLedgerIsImmutableIsolatedAndAudited(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	ledger := f.store.CuratorLedger()
	now := time.Now().UTC()
	if _, err := ledger.Begin(ctx, f.ic, now); err != nil {
		t.Fatal(err)
	}
	row := curator.Action{Seq: 0, Step: 0, Kind: curator.KindModel, Name: "m", InputDigest: curator.DigestOf("prompt body"), OutputDigest: curator.DigestOf("reply"),
		Outcome: curator.OutcomeOK, Reason: "read_evidence", Payload: []byte(`{"action":"read_evidence","args":{"id":"x"}}`), EvidenceIDs: []string{"x"}}
	if err := ledger.Append(ctx, f.ic, row); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Append(ctx, f.ic, row); err != nil {
		t.Fatalf("a replayed append must be idempotent: %v", err)
	}
	rows, err := ledger.Actions(ctx, f.ic)
	if err != nil || len(rows) != 1 || !sameJSON(rows[0].Payload, row.Payload) || rows[0].InputDigest != row.InputDigest {
		t.Fatalf("rows %+v %v", rows, err)
	}
	// A payload with a secret is refused. A malformed digest is refused.
	bad := row
	bad.Seq, bad.Step, bad.Payload = 1, 1, []byte(`{"action":"abstain","args":{"note":"ghp_abcdefghijklmnopqrstuvwxyz0123456789"}}`)
	if err := ledger.Append(ctx, f.ic, bad); err == nil {
		t.Fatal("a payload with a secret was stored")
	}
	bad.Payload, bad.InputDigest = nil, "the raw prompt text"
	if err := ledger.Append(ctx, f.ic, bad); err == nil {
		t.Fatal("a raw prompt was stored in a digest column")
	}
	// Immutability: no UPDATE or DELETE for the runtime role, and a trigger for everyone.
	for name, query := range map[string]string{
		"update":   `UPDATE curator_actions SET outcome='denied' WHERE workspace_id=$1`,
		"delete":   `DELETE FROM curator_actions WHERE workspace_id=$1`,
		"decision": `UPDATE curator_decisions SET risk_level='low' WHERE workspace_id=$1`,
	} {
		if err := f.exec(t, f.app, query, f.ws); err == nil {
			t.Errorf("the runtime role could %s", name)
		}
	}
	if err := f.exec(t, f.admin, `UPDATE curator_actions SET outcome='denied' WHERE workspace_id=$1`, f.ws); err == nil {
		t.Error("even the installer could rewrite an action")
	}
	d := curator.ProposalDecision{SchemaVersion: curator.SchemaVersion, Decision: curator.DecisionInsufficient, Method: "model", AbstainReason: curator.ReasonBudget,
		ReasonDetail: "model-calls", Summary: "stopped", Risk: "low", Model: "m", PromptVersion: curator.PromptVersion, Budget: curator.BudgetUse{ModelCalls: 4}}
	if err := ledger.SaveDecision(ctx, f.ic, d); err != nil {
		t.Fatal(err)
	}
	changed := d
	changed.Decision = curator.DecisionUpdate
	if err := ledger.SaveDecision(ctx, f.ic, changed); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ledger.Decision(ctx, f.ic)
	if err != nil || !ok || got.Decision != curator.DecisionInsufficient {
		t.Fatalf("a decision must be final: %+v %v", got, err)
	}
	var audits int
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='curator-decision'`, f.ws).Scan(&audits); err != nil {
			return err
		}
		return audit.Verify(ctx, tx, f.ws)
	}); err != nil || audits != 1 {
		t.Fatalf("audit events=%d %v", audits, err)
	}
	// Row-level security: another workspace sees none of it.
	other := "curator-other-" + uuid.NewString()
	if err := f.admin.CreateWorkspace(ctx, postgres.Workspace{ID: other, DisplayName: other, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"curator_budgets", "curator_actions", "curator_payloads", "curator_decisions"} {
		var n int
		if err := f.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n)
		}); err != nil || n != 0 {
			t.Errorf("%s visible across workspaces: n=%d %v", table, n, err)
		}
		if err := f.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+table+` SELECT * FROM `+table+` WHERE false`)
			return err
		}); err != nil {
			t.Errorf("%s: %v", table, err)
		}
	}
	err = f.app.WithWorkspace(ctx, other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,kind,name,outcome) VALUES ($1,$2,9,9,'tool','x','ok')`, f.ws, f.in.AttemptID)
		return err
	})
	if err == nil {
		t.Error("a workspace wrote an action row for another workspace")
	}
	// Replay payloads expire under retention. The immutable row stays.
	if err := f.exec(t, f.admin, `UPDATE curator_payloads SET expires_at=now()-interval '1 minute' WHERE workspace_id=$1`, f.ws); err != nil {
		t.Fatal(err)
	}
	if err := f.app.EnforceRetention(ctx, f.ws); err != nil {
		t.Fatal(err)
	}
	rows, err = ledger.Actions(ctx, f.ic)
	if err != nil || len(rows) != 1 || len(rows[0].Payload) != 0 {
		t.Fatalf("after retention: %+v %v", rows, err)
	}
}

// 28-G: experience and feedback are readable only when linked to this
// attempt. Correction text and other workspaces are never returned.
func Test28GObservationReadsAreScoped(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	const secretCorrection = "CORRECTION-CANARY-kf28"
	event, outside := uuid.NewString(), uuid.NewString()
	candidate := uuid.NewString()
	sig := strings.Repeat("c", 64)
	if err := f.admin.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		for _, id := range []string{event, outside} {
			if _, err := tx.Exec(ctx, `INSERT INTO experience_events(workspace_id,id,actor_id,client_event_id,run_id,schema_version,event_type,sequence,
                occurred_at,received_at,source,payload_digest,expires_at,task_kind,outcome,error_code,correction_text)
                VALUES ($1,$2,'actor',$5,'run-1',1,'human.corrected',0,now(),now(),'native',$3,now()+interval '1 day','labelling','failure','scan_failed',$4)`,
				f.ws, id, strings.Repeat("d", 64), secretCorrection, "e-"+id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO experience_knowledge_links(workspace_id,event_id,ordinal,actor_id,run_id,link_kind,knowledge_uri,release_sha,observed_at)
            VALUES ($1,$2,0,'actor','run-1','used','kb://ops/runbooks/pallet-labelling','unknown',now())`, f.ws, event); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,
            observed_release,window_start,first_seen,last_seen,severity,status)
            VALUES ($1,$2,1,'human-correction',$3,$3,'labelling','stale_ref','kb://ops/runbooks/pallet-labelling','unknown',now(),now(),now(),'high','linked')`, f.ws, candidate, sig); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO candidate_signals(workspace_id,candidate_id,event_id,detector_version,signature,run_id,actor_id,reason_code,counted,release,occurred_at)
            VALUES ($1,$2,$3,1,$4,'run-1','actor','correction',true,'unknown',now())`, f.ws, candidate, event, sig); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO candidate_gap_links(workspace_id,candidate_id,state,client_event_id,gap_id) VALUES ($1,$2,'created',$4,$3)`, f.ws, candidate, f.in.GapID, "candidate:"+candidate)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	experience, feedback, err := f.store.CuratorScope(ctx, f.in)
	if err != nil || len(experience) != 1 || experience[0] != event || len(feedback) != 0 {
		t.Fatalf("scope: %v %v %v", experience, feedback, err)
	}
	view, err := f.store.ReadExperience(ctx, f.in, event)
	if err != nil || view.EventType != "human.corrected" || view.ErrorCode != "scan_failed" || !view.HasCorrection || len(view.KnowledgeURIs) != 1 {
		t.Fatalf("view %+v %v", view, err)
	}
	if text, _ := jsonOf(view); strings.Contains(text, secretCorrection) {
		t.Fatal("correction text was exposed to the curator")
	}
	if _, err = f.store.ReadExperience(ctx, f.in, outside); !errors.Is(err, curator.ErrDenied) {
		t.Fatalf("an event that is not linked to the gap: %v", err)
	}
	if _, err = f.store.ReadFeedback(ctx, f.in, uuid.NewString()); !errors.Is(err, curator.ErrDenied) {
		t.Fatalf("feedback that is not reserved for the attempt: %v", err)
	}
	foreign := Store{DB: f.app, Workspace: "someone-else", PolicyVersion: "test"}
	if _, err = foreign.ReadExperience(ctx, f.in, event); err == nil {
		t.Fatal("another workspace read an experience event")
	}
}

func jsonOf(v any) (string, error) {
	var b strings.Builder
	err := jsonEncode(&b, v)
	return b.String(), err
}

func jsonEncode(b *strings.Builder, v any) error {
	raw, err := json.Marshal(v)
	b.Write(raw)
	return err
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ra, _ := json.Marshal(x)
	rb, _ := json.Marshal(y)
	return string(ra) == string(rb)
}
