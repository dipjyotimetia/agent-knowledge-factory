package experience_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *testClock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = t }

type rig struct {
	admin, app *postgres.DB
	ws         string
	svc        *experience.Service
	clock      *testClock
}

func enabled() config.Experience {
	return config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 1000}
}

func newRig(t *testing.T, cfg config.Experience) rig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "exp-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{at: fixedNow}
	svc := experience.NewService(app, cfg)
	svc.Clock = clock.now
	return rig{admin: admin, app: app, ws: ws, svc: svc, clock: clock}
}

func (r rig) agent(actor string) auth.Principal {
	return auth.Principal{WorkspaceID: r.ws, Role: auth.RoleAgent, ActorID: actor}
}

func batch(t *testing.T, events ...map[string]any) []byte {
	t.Helper()
	out, err := json.Marshal(map[string]any{"schema_version": 1, "events": events})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// runEvents builds a complete, valid run of events for the given identifiers.
func runEvents(prefix, run string) []map[string]any {
	sum := sha256.Sum256([]byte(prefix))
	trace := hex.EncodeToString(sum[:16])
	return []map[string]any{
		{"schema_version": 1, "client_event_id": prefix + "-start", "run_id": run, "event_type": "run.started", "occurred_at": "2026-11-02T11:00:00Z", "sequence": 0,
			"trace_id": trace, "task_kind": "payment-reconciliation", "attributes": map[string]any{"agent_version": "1.0", "active_revision": sha40}},
		{"schema_version": 1, "client_event_id": prefix + "-retrieved", "run_id": run, "event_type": "knowledge.retrieved", "occurred_at": "2026-11-02T11:00:01Z", "sequence": 1,
			"knowledge_refs": []map[string]string{{"uri": "kb://banking/events/movement-lifecycle", "release_sha": sha40}}},
		{"schema_version": 1, "client_event_id": prefix + "-tool", "run_id": run, "event_type": "tool.completed", "occurred_at": "2026-11-02T11:00:02Z", "sequence": 2,
			"tool_name": "query-movements", "outcome": "success", "duration_ms": 90},
		{"schema_version": 1, "client_event_id": prefix + "-done", "run_id": run, "event_type": "run.completed", "occurred_at": "2026-11-02T11:00:03Z", "sequence": 3},
	}
}

func (r rig) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE workspace_id=$1", r.ws).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (r rig) ingest(t *testing.T, actor string, events ...map[string]any) experience.Result {
	t.Helper()
	res, err := r.svc.IngestNative(context.Background(), r.agent(actor), batch(t, events...))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func statuses(res experience.Result) []experience.Status {
	out := make([]experience.Status, len(res.Receipts))
	for i, r := range res.Receipts {
		out[i] = r.Status
	}
	return out
}

func allStatus(res experience.Result, want experience.Status) bool {
	for _, got := range statuses(res) {
		if got != want {
			return false
		}
	}
	return len(res.Receipts) > 0
}

// Test26BDuplicateDeliveryAndConflict: duplicate delivery returns the same
// receipt without a new row. A reused key with different content is a conflict
// and nothing from that batch is stored.
func Test26BDuplicateDeliveryAndConflict(t *testing.T) {
	r := newRig(t, enabled())
	events := runEvents("dup", "run-dup")
	first := r.ingest(t, "qe", events...)
	if !allStatus(first, experience.StatusAccepted) {
		t.Fatalf("first = %v", statuses(first))
	}
	again := r.ingest(t, "qe", events...)
	if !allStatus(again, experience.StatusDuplicate) {
		t.Fatalf("second = %v", statuses(again))
	}
	for i := range first.Receipts {
		if first.Receipts[i].ReceiptID != again.Receipts[i].ReceiptID || first.Receipts[i].EventID != again.Receipts[i].EventID {
			t.Fatalf("receipt %d changed on duplicate delivery", i)
		}
	}
	if r.count(t, "experience_events") != 4 || r.count(t, "ingestion_receipts") != 4 {
		t.Fatalf("duplicate delivery wrote rows: events=%d receipts=%d", r.count(t, "experience_events"), r.count(t, "ingestion_receipts"))
	}
	summary, err := r.svc.Store.GetRun(context.Background(), r.ws, "run-dup", "qe")
	if err != nil || summary.EventCount != 4 || summary.ToolCalls != 1 {
		t.Fatalf("summary double counted: %+v %v", summary, err)
	}

	changed := runEvents("dup", "run-dup")
	changed[2]["outcome"] = "failure"
	fresh := map[string]any{"schema_version": 1, "client_event_id": "dup-new", "run_id": "run-dup", "event_type": "human.corrected",
		"occurred_at": "2026-11-02T11:00:04Z", "sequence": 4}
	_, err = r.svc.IngestNative(context.Background(), r.agent("qe"), batch(t, fresh, changed[2]))
	if !errors.Is(err, experience.ErrConflict) {
		t.Fatalf("conflicting key err = %v", err)
	}
	if r.count(t, "experience_events") != 4 || r.count(t, "ingestion_receipts") != 4 {
		t.Fatal("a conflicting batch stored rows")
	}
	// The same key twice in one batch with different content also conflicts.
	twin := runEvents("twin", "run-twin")[0]
	other := runEvents("twin", "run-twin")[0]
	other["task_kind"] = "different"
	if _, err := r.svc.IngestNative(context.Background(), r.agent("qe"), batch(t, twin, other)); !errors.Is(err, experience.ErrConflict) {
		t.Fatalf("in-batch conflict err = %v", err)
	}
	// The same key twice in one batch with the same content is a duplicate.
	res := r.ingest(t, "qe", twin, twin)
	if got := statuses(res); got[0] != experience.StatusAccepted || got[1] != experience.StatusDuplicate || res.Receipts[0].ReceiptID != res.Receipts[1].ReceiptID {
		t.Fatalf("in-batch duplicate = %v", got)
	}
}

// Test26BReorderedDeliveryIsDeterministic: reordering events within and across
// batches yields the same run summary as in-order delivery.
func Test26BReorderedDeliveryIsDeterministic(t *testing.T) {
	inOrder := newRig(t, enabled())
	events := runEvents("ord", "run-ord")
	inOrder.ingest(t, "qe", events...)
	want, err := inOrder.svc.Store.GetRun(context.Background(), inOrder.ws, "run-ord", "")
	if err != nil {
		t.Fatal(err)
	}
	if !want.Complete || want.Status != "completed" || want.Outcome != experience.OutcomeUnknown {
		t.Fatalf("baseline = %+v", want)
	}

	reordered := newRig(t, enabled())
	// Completion first, then the start in a later batch, then the rest reversed.
	reordered.ingest(t, "qe", events[3])
	mid, err := reordered.svc.Store.GetRun(context.Background(), reordered.ws, "run-ord", "qe")
	if err != nil || mid.Complete || mid.Status != "completed" || mid.Outcome != experience.OutcomeUnknown || len(mid.Missing) != 1 {
		t.Fatalf("partial run = %+v err=%v", mid, err)
	}
	reordered.ingest(t, "qe", events[0])
	reordered.ingest(t, "qe", events[2], events[1], events[3])
	got, err := reordered.svc.Store.GetRun(context.Background(), reordered.ws, "run-ord", "")
	if err != nil {
		t.Fatal(err)
	}
	norm := func(s experience.Summary) experience.Summary {
		s.CreatedAt, s.UpdatedAt, s.ExpiresAt = time.Time{}, time.Time{}, time.Time{}
		s.FirstReceivedAt, s.LastReceivedAt = time.Time{}, time.Time{}
		s.WorkspaceID = ""
		return s
	}
	if !reflect.DeepEqual(norm(got), norm(want)) {
		t.Fatalf("reordered delivery changed the summary:\n%+v\n%+v", norm(got), norm(want))
	}
}

// Test26BConcurrentDuplicateDelivery: two simultaneous deliveries of one batch
// store it exactly once. A barrier releases both goroutines together.
func Test26BConcurrentDuplicateDelivery(t *testing.T) {
	r := newRig(t, enabled())
	body := batch(t, runEvents("cc", "run-cc")...)
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	results := make([]experience.Result, 4)
	errs := make([]error, 4)
	for i := range results {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			results[i], errs[i] = r.svc.IngestNative(context.Background(), r.agent("qe"), body)
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	accepted, duplicate := 0, 0
	for i := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		a, d, _ := results[i].Counts()
		accepted, duplicate = accepted+a, duplicate+d
	}
	if accepted != 4 || duplicate != 12 || r.count(t, "experience_events") != 4 {
		t.Fatalf("accepted=%d duplicate=%d rows=%d", accepted, duplicate, r.count(t, "experience_events"))
	}
}

// Test26CCrossActorAndWorkspaceIsolation: an actor cannot attach events to
// another actor's run or trace, and a workspace cannot see or write another's
// rows under the non-superuser role.
func Test26CCrossActorAndWorkspaceIsolation(t *testing.T) {
	r := newRig(t, enabled())
	r.ingest(t, "alice", runEvents("a", "run-alice")...)

	intruder := runEvents("b", "run-alice")[3]
	res := r.ingest(t, "bob", intruder)
	if res.Receipts[0].Status != experience.StatusRejected || res.Receipts[0].Reason != experience.ReasonRunUnavailable {
		t.Fatalf("cross-actor run attach: %+v", res.Receipts[0])
	}
	// Alice's trace ID cannot be reused by Bob on his own run.
	own := runEvents("b2", "run-bob")[0]
	own["trace_id"] = runEvents("a", "run-alice")[0]["trace_id"]
	res = r.ingest(t, "bob", own)
	if res.Receipts[0].Status != experience.StatusRejected || res.Receipts[0].Reason != experience.ReasonTraceUnavailable {
		t.Fatalf("cross-actor trace attach: %+v", res.Receipts[0])
	}
	// Both denials look the same to the caller whether or not the object exists.
	missing := runEvents("b3", "run-nobody-owns")[3]
	if got := r.ingest(t, "bob", missing); got.Receipts[0].Status != experience.StatusAccepted {
		t.Fatalf("own new run rejected: %+v", got.Receipts[0])
	}
	// Alice's summary is untouched by the intrusion attempt.
	sum, err := r.svc.Store.GetRun(context.Background(), r.ws, "run-alice", "alice")
	if err != nil || sum.EventCount != 4 || sum.ActorID != "alice" {
		t.Fatalf("owner summary changed: %+v %v", sum, err)
	}
	if _, err := r.svc.Store.GetRun(context.Background(), r.ws, "run-alice", "bob"); !errors.Is(err, experience.ErrNotFound) {
		t.Fatalf("other actor read the run: %v", err)
	}
	var foreign int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM experience_events WHERE workspace_id=$1 AND actor_id='bob' AND run_id='run-alice'`, r.ws).Scan(&foreign)
	}); err != nil || foreign != 0 {
		t.Fatalf("intruder rows = %d err=%v", foreign, err)
	}

	// A run that already has an imported trace belongs to the trace owner.
	ref, err := (traces.Store{DB: r.app}).Import(context.Background(), auth.Principal{WorkspaceID: r.ws, ActorID: "operator", Role: auth.RoleCurator},
		"run-traced", "carol", []byte(`[{"gen_ai.human":"fixture"}]`))
	if err != nil || ref == "" {
		t.Fatal(err)
	}
	traced := runEvents("t", "run-traced")[3]
	if got := r.ingest(t, "bob", traced); got.Receipts[0].Reason != experience.ReasonRunUnavailable {
		t.Fatalf("attached to another actor's trace run: %+v", got.Receipts[0])
	}
	if got := r.ingest(t, "carol", traced); got.Receipts[0].Status != experience.StatusAccepted {
		t.Fatalf("trace owner rejected: %+v", got.Receipts[0])
	}

	// Workspace isolation under the app role: another workspace sees nothing,
	// and cannot insert a row for this one.
	other := "exp-" + uuid.NewString()
	if err := r.admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: other, DisplayName: other}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"experience_events", "experience_knowledge_links", "experience_run_summaries", "ingestion_receipts"} {
		var visible int
		if err := r.app.WithWorkspace(context.Background(), other, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&visible)
		}); err != nil || visible != 0 {
			t.Errorf("%s visible across workspaces: %d %v", table, visible, err)
		}
	}
	err = r.app.WithWorkspace(context.Background(), other, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO ingestion_receipts(workspace_id,id,batch_id,position,actor_id,status,reason_code,received_at,expires_at)
			VALUES ($1,$2,$3,0,'x','rejected','invalid_field',now(),now())`, r.ws, uuid.NewString(), uuid.NewString())
		return err
	})
	if err == nil {
		t.Fatal("row-level security allowed a write into another workspace")
	}
	// The same run ID in another workspace is an independent run.
	r2 := rig{admin: r.admin, app: r.app, ws: other, svc: r.svc, clock: r.clock}
	if got := r2.ingest(t, "bob", runEvents("w", "run-alice")...); !allStatus(got, experience.StatusAccepted) {
		t.Fatalf("same run id in a second workspace: %v", statuses(got))
	}
	// Events are append-only for the app role.
	err = r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE experience_events SET outcome='success' WHERE workspace_id=$1`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("app role may update experience events")
	}
}

func scanTables(t *testing.T, r rig, needles ...string) {
	t.Helper()
	for _, table := range []string{"experience_events", "experience_knowledge_links", "experience_run_summaries", "ingestion_receipts", "audit_events"} {
		var dump string
		err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT coalesce(string_agg(t::text, ' '), '') FROM "+table+" t WHERE workspace_id=$1", r.ws).Scan(&dump)
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, needle := range needles {
			if strings.Contains(dump, needle) {
				t.Errorf("%s contains sentinel %q", table, needle)
			}
		}
	}
}

// Test26DSecretsAndCustomerDataNeverPersisted: secret-bearing events are
// rejected, customer identifiers are redacted, and no sentinel reaches any
// experience table or the audit chain. The audit record names rules only.
func Test26DSecretsAndCustomerDataNeverPersisted(t *testing.T) {
	r := newRig(t, enabled())
	good := runEvents("ok", "run-sec")
	secretRun := runEvents("s1", "run-sec")[3]
	secretRun["client_event_id"] = "s1-" + awsSentinel
	secretCorrection := map[string]any{"schema_version": 1, "client_event_id": "s2", "run_id": "run-sec", "event_type": "human.corrected",
		"occurred_at": "2026-11-02T11:00:05Z", "sequence": 9, "correction_text": "the token: " + ghSentinel + " was used"}
	customer := map[string]any{"schema_version": 1, "client_event_id": "s3", "run_id": "run-sec", "event_type": "human.corrected",
		"occurred_at": "2026-11-02T11:00:06Z", "sequence": 10, "correction_text": "Refund customer jane.doe@example.test card 4111 1111 1111 1111"}
	unknown := map[string]any{"schema_version": 1, "client_event_id": "s4", "run_id": "run-sec", "event_type": "run.started",
		"occurred_at": "2026-11-02T11:00:07Z", "sequence": 11, "prompt": "entire transcript SENTINEL-PROMPT"}
	future := map[string]any{"schema_version": 1, "client_event_id": "s5", "run_id": "run-sec", "event_type": "run.started",
		"occurred_at": "2027-01-01T00:00:00Z", "sequence": 12}
	res := r.ingest(t, "qe", append(good, secretRun, secretCorrection, customer, unknown, future)...)
	want := []experience.Status{experience.StatusAccepted, experience.StatusAccepted, experience.StatusAccepted, experience.StatusAccepted,
		experience.StatusRejected, experience.StatusRejected, experience.StatusAccepted, experience.StatusRejected, experience.StatusRejected}
	if got := statuses(res); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("statuses = %v", got)
	}
	reasons := []string{res.Receipts[4].Reason, res.Receipts[5].Reason, res.Receipts[7].Reason, res.Receipts[8].Reason}
	if fmt.Sprint(reasons) != fmt.Sprint([]string{"secret_detected", "secret_detected", "unknown_field", "timestamp_future"}) {
		t.Fatalf("reasons = %v", reasons)
	}
	scanTables(t, r, awsSentinel, ghSentinel, "SENTINEL-PROMPT", "jane.doe", "4111 1111")
	var text string
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT correction_text FROM experience_events WHERE workspace_id=$1 AND client_event_id='s3'`, r.ws).Scan(&text)
	}); err != nil || !strings.Contains(text, "[redacted-email]") || !strings.Contains(text, "[redacted-card]") {
		t.Fatalf("stored correction = %q err=%v", text, err)
	}
	// The rejection is audited with rule names only and the chain verifies.
	var details string
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		if err := audit.Verify(ctx, tx, r.ws); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT details::text FROM audit_events WHERE workspace_id=$1 AND action='reject-secret'`, r.ws).Scan(&details)
	}); err != nil || !strings.Contains(details, "aws-access-key") || !strings.Contains(details, `"redacted": true`) {
		t.Fatalf("audit details = %q err=%v", details, err)
	}
	// Rejected receipts carry a reason code and no payload digest or client ID.
	var withDigest int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM ingestion_receipts WHERE workspace_id=$1 AND status='rejected' AND (payload_digest IS NOT NULL OR client_event_id IS NOT NULL)`, r.ws).Scan(&withDigest)
	}); err != nil || withDigest != 0 {
		t.Fatalf("rejected receipts keep content: %d %v", withDigest, err)
	}
}

// Test26DCorrectionTextNotStoredWithoutOptIn: text is dropped and the receipt
// says so.
func Test26DCorrectionTextNotStoredWithoutOptIn(t *testing.T) {
	cfg := enabled()
	cfg.AllowCorrectionText = false
	r := newRig(t, cfg)
	ev := map[string]any{"schema_version": 1, "client_event_id": "c1", "run_id": "run-c", "event_type": "human.corrected",
		"occurred_at": "2026-11-02T11:00:05Z", "sequence": 1, "correction_text": "SENTINEL-CORRECTION"}
	res := r.ingest(t, "qe", ev)
	if res.Receipts[0].Status != experience.StatusAccepted || res.Receipts[0].Reason != experience.ReasonTextDropped {
		t.Fatalf("receipt = %+v", res.Receipts[0])
	}
	scanTables(t, r, "SENTINEL-CORRECTION")
	events, err := r.svc.Store.ListEvents(context.Background(), r.ws, experience.Cursor{}, 10, experience.EventFilter{})
	if err != nil || len(events) != 1 || events[0].CorrectionText != "" {
		t.Fatalf("events = %+v %v", events, err)
	}
}

// Test26ERateLimitRetryAndCancellation: a quota failure rejects the whole batch
// and persists nothing; the retry succeeds in a later window; duplicates never
// consume quota; a cancelled request is retryable and cannot double count.
func Test26ERateLimitRetryAndCancellation(t *testing.T) {
	cfg := enabled()
	cfg.RateEventsPerMinute = 5
	r := newRig(t, cfg)
	events := runEvents("rl", "run-rl")
	r.ingest(t, "qe", events[:3]...)
	_, err := r.svc.IngestNative(context.Background(), r.agent("qe"), batch(t, events[3], runEvents("rl2", "run-rl2")[0], runEvents("rl3", "run-rl3")[1]))
	if !errors.Is(err, experience.ErrRateLimited) {
		t.Fatalf("err = %v", err)
	}
	if r.count(t, "experience_events") != 3 || r.count(t, "ingestion_receipts") != 3 {
		t.Fatal("a rate-limited batch persisted rows")
	}
	// Duplicates are free, and another actor has its own quota.
	if got := r.ingest(t, "qe", events[:3]...); !allStatus(got, experience.StatusDuplicate) {
		t.Fatalf("duplicates = %v", statuses(got))
	}
	if got := r.ingest(t, "other", runEvents("o", "run-other")...); !allStatus(got, experience.StatusAccepted) {
		t.Fatalf("other actor = %v", statuses(got))
	}
	r.clock.set(fixedNow.Add(61 * time.Second))
	if got := r.ingest(t, "qe", events[3]); !allStatus(got, experience.StatusAccepted) {
		t.Fatalf("retry after the window = %v", statuses(got))
	}

	// Cancellation: nothing is stored, the error is retryable, and the retry
	// with the same IDs is stored exactly once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := batch(t, runEvents("cx", "run-cx")...)
	if _, err := r.svc.IngestNative(ctx, r.agent("cx"), body); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got, err := r.svc.IngestNative(context.Background(), r.agent("cx"), body); err != nil || !allStatus(got, experience.StatusAccepted) {
		t.Fatalf("retry = %v %v", got, err)
	}
	if got, err := r.svc.IngestNative(context.Background(), r.agent("cx"), body); err != nil || !allStatus(got, experience.StatusDuplicate) {
		t.Fatalf("second retry = %v %v", got, err)
	}
}

func Test26ERunEventLimit(t *testing.T) {
	cfg := enabled()
	cfg.MaxEventsPerRun = 3
	r := newRig(t, cfg)
	res := r.ingest(t, "qe", runEvents("lim", "run-lim")...)
	if got := statuses(res); fmt.Sprint(got) != fmt.Sprint([]experience.Status{"accepted", "accepted", "accepted", "rejected"}) || res.Receipts[3].Reason != experience.ReasonRunLimit {
		t.Fatalf("statuses = %v %+v", got, res.Receipts[3])
	}
}

// Test26ERetentionRemovesContentButKeepsReceipts: expired events, links and
// summaries are deleted, content-free receipts survive their own longer window,
// a retry after expiry reports a duplicate without resurrecting content, and a
// second pass after the receipt window removes the receipts.
func Test26ERetentionRemovesContentButKeepsReceipts(t *testing.T) {
	r := newRig(t, enabled())
	r.clock.set(time.Now().UTC().Add(-45 * 24 * time.Hour))
	events := runEvents("ret", "run-ret")
	for _, ev := range events {
		ev["occurred_at"] = r.clock.now().Add(-time.Minute).Format(time.RFC3339)
	}
	r.ingest(t, "qe", events...)
	if r.count(t, "experience_events") != 4 || r.count(t, "experience_knowledge_links") != 1 || r.count(t, "experience_run_summaries") != 1 {
		t.Fatal("setup rows missing")
	}
	if err := r.app.EnforceRetention(context.Background(), r.ws); err != nil {
		t.Fatal(err)
	}
	if r.count(t, "experience_events") != 0 || r.count(t, "experience_knowledge_links") != 0 || r.count(t, "experience_run_summaries") != 0 {
		t.Fatal("expired content survived retention")
	}
	if r.count(t, "ingestion_receipts") != 4 {
		t.Fatalf("receipts = %d, want 4 until the receipt window ends", r.count(t, "ingestion_receipts"))
	}
	r.clock.set(time.Now().UTC())
	res := r.ingest(t, "qe", events...)
	if !allStatus(res, experience.StatusDuplicate) || r.count(t, "experience_events") != 0 {
		t.Fatalf("retry after expiry resurrected content: %v", statuses(res))
	}
	// Content-free receipts expire too once their own window passes.
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE ingestion_receipts SET expires_at=received_at WHERE workspace_id=$1`, r.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.app.EnforceRetention(context.Background(), r.ws); err != nil {
		t.Fatal(err)
	}
	if r.count(t, "ingestion_receipts") != 0 {
		t.Fatal("expired receipts survived")
	}
	var details string
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT details::text FROM audit_events WHERE workspace_id=$1 AND action='retain-experience' ORDER BY chain_seq LIMIT 1`, r.ws).Scan(&details)
	}); err != nil || !strings.Contains(details, "events") {
		t.Fatalf("retention audit = %q %v", details, err)
	}
	// An event older than the retention window is not accepted at all.
	stale := runEvents("old", "run-old")[0]
	stale["occurred_at"] = r.clock.now().Add(-40 * 24 * time.Hour).Format(time.RFC3339)
	if got := r.ingest(t, "qe", stale); got.Receipts[0].Reason != experience.ReasonTimestampExpired {
		t.Fatalf("stale event = %+v", got.Receipts[0])
	}
}

// Test26FConsumerInterface: downstream consumers read immutable events by
// cursor, observed knowledge links and run summaries. Nothing is proposed,
// reported or published by ingestion.
func Test26FConsumerInterface(t *testing.T) {
	r := newRig(t, enabled())
	events := runEvents("f", "run-f")
	events[3]["attributes"] = map[string]any{"check_ref": "ci-4411", "check_outcome": "success"}
	events[3]["outcome"] = "failure"
	r.ingest(t, "qe", events[:2]...)
	checkpoint := experience.Cursor{}
	ctx := context.Background()
	page, err := r.svc.Store.ListEvents(ctx, r.ws, checkpoint, 1, experience.EventFilter{})
	if err != nil || len(page) != 1 {
		t.Fatalf("page = %d %v", len(page), err)
	}
	checkpoint = experience.EventCursor(page[0])
	backlog, err := r.svc.Store.Backlog(ctx, r.ws, checkpoint)
	if err != nil || backlog.Events != 1 || backlog.OldestReceived == nil {
		t.Fatalf("backlog = %+v %v", backlog, err)
	}
	r.ingest(t, "qe", events[2:]...)
	seen := map[string]bool{page[0].ID: true}
	order := []string{page[0].ClientEventID}
	for {
		page, err = r.svc.Store.ListEvents(ctx, r.ws, checkpoint, 2, experience.EventFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, ev := range page {
			if seen[ev.ID] {
				t.Fatalf("event %s delivered twice", ev.ID)
			}
			seen[ev.ID] = true
			order = append(order, ev.ClientEventID)
			if ev.WorkspaceID != r.ws || ev.ActorID != "qe" || ev.PayloadDigest == "" || ev.Source != experience.SourceNative {
				t.Errorf("server fields = %+v", ev)
			}
		}
		checkpoint = experience.EventCursor(page[len(page)-1])
	}
	if fmt.Sprint(order) != "[f-start f-retrieved f-tool f-done]" || len(seen) != 4 {
		t.Fatalf("order = %v", order)
	}
	// The cursor round-trips through its string form.
	parsed, err := experience.ParseCursor(checkpoint.String())
	if err != nil || !parsed.At.Equal(checkpoint.At) || parsed.ID != checkpoint.ID {
		t.Fatalf("cursor = %+v %v", parsed, err)
	}
	if _, err := experience.ParseCursor("garbage"); err == nil {
		t.Fatal("bad cursor accepted")
	}
	links, err := r.svc.Store.ListLinks(ctx, r.ws, experience.LinkFilter{URI: "kb://banking/events/movement-lifecycle", ReleaseSHA: sha40}, 10)
	if err != nil || len(links) != 1 || links[0].Provenance != "observed" || links[0].Kind != "retrieved" || links[0].RunID != "run-f" {
		t.Fatalf("links = %+v %v", links, err)
	}
	sum, err := r.svc.Store.GetRun(ctx, r.ws, "run-f", "")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Outcome != experience.OutcomeSuccess || sum.OutcomeSource != experience.SourceIndependentCheck || sum.CheckRef != "ci-4411" ||
		sum.ReportedOutcome != experience.OutcomeFailure || sum.ActiveRevision != sha40 || sum.ToolCalls != 1 ||
		fmt.Sprint(sum.KnowledgeRevisions) != "["+sha40+"]" || sum.TaskKind != "payment-reconciliation" {
		t.Fatalf("summary = %+v", sum)
	}
	runs, err := r.svc.Store.ListRuns(ctx, r.ws, "qe", experience.Cursor{}, 10)
	if err != nil || len(runs) != 1 || runs[0].RunID != "run-f" {
		t.Fatalf("runs = %+v %v", runs, err)
	}
	if more, err := r.svc.Store.ListRuns(ctx, r.ws, "qe", experience.RunCursor(runs[0]), 10); err != nil || len(more) != 0 {
		t.Fatalf("runs after cursor = %+v %v", more, err)
	}
	if none, err := r.svc.Store.ListRuns(ctx, r.ws, "someone-else", experience.Cursor{}, 10); err != nil || len(none) != 0 {
		t.Fatalf("other actor's runs = %+v %v", none, err)
	}
	// Ingestion creates no gap, proposal, publication or evaluation work.
	for _, table := range []string{"gap_reports", "proposals", "publication_operations", "investigation_attempts", "evaluation_runs"} {
		if n := r.count(t, table); n != 0 {
			t.Errorf("ingestion created %d %s rows", n, table)
		}
	}
	stats, err := r.svc.Store.Stats(ctx, r.ws, fixedNow)
	if err != nil || stats.Events != 4 || stats.Runs != 1 || stats.RunsByOutcome["success"] != 1 || stats.ReceiptsAccepted != 4 || stats.MaxIngestLagMillis < 0 {
		t.Fatalf("stats = %+v %v", stats, err)
	}
}

// Test26FCursorSurvivesIdenticalClock: batches received with the same clock
// value still get strictly increasing received_at, so a checkpoint never skips
// a later batch.
func Test26FCursorSurvivesIdenticalClock(t *testing.T) {
	r := newRig(t, enabled())
	ctx := context.Background()
	r.ingest(t, "qe", runEvents("one", "run-1")...)
	first, err := r.svc.Store.ListEvents(ctx, r.ws, experience.Cursor{}, 100, experience.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := experience.EventCursor(first[len(first)-1])
	r.ingest(t, "qe", runEvents("two", "run-2")...)
	second, err := r.svc.Store.ListEvents(ctx, r.ws, checkpoint, 100, experience.EventFilter{})
	if err != nil || len(second) != 4 {
		t.Fatalf("second batch seen = %d %v", len(second), err)
	}
	for _, ev := range second {
		if !ev.ReceivedAt.After(checkpoint.At) {
			t.Fatal("received_at did not advance")
		}
	}
}

// Test26BRebuildMatchesStoredSummary: the summary is a pure function of the
// immutable events.
func Test26BRebuildMatchesStoredSummary(t *testing.T) {
	r := newRig(t, enabled())
	r.ingest(t, "qe", runEvents("rb", "run-rb")...)
	ctx := context.Background()
	before, err := r.svc.Store.GetRun(ctx, r.ws, "run-rb", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.Store.RebuildRun(ctx, r.ws, "run-rb", fixedNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	after, err := r.svc.Store.GetRun(ctx, r.ws, "run-rb", "")
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatal("rebuild did not run")
	}
	after.UpdatedAt = before.UpdatedAt
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rebuild differs:\n%+v\n%+v", before, after)
	}
	if err := r.svc.Store.RebuildRun(ctx, r.ws, "no-such-run", fixedNow); !errors.Is(err, experience.ErrNotFound) {
		t.Fatalf("rebuild missing = %v", err)
	}
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }
