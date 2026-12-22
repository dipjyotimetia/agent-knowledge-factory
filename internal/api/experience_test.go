package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	sha40       = "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"
	awsSentinel = "AKIAABCDEFGHIJKLMNOP"
)

var expNow = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

type expRig struct {
	admin, app *postgres.DB
	ws         string
	handler    http.Handler
	svc        *experience.Service
	logs       *bytes.Buffer
}

func newExpRig(t *testing.T, cfg config.Experience) expRig {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	ws := "exp-" + uuid.NewString()
	if err := admin.CreateWorkspace(context.Background(), postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
		t.Fatal(err)
	}
	az, err := auth.New([]config.Token{
		{Token: "alice", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"},
		{Token: "bob", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "bob"},
		{Token: "legacy", WorkspaceID: ws, Role: auth.RoleAgent},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "operator"},
		{Token: "reviewer", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	svc := experience.NewService(app, cfg)
	svc.Clock = func() time.Time { return expNow }
	srv := api.New(api.Deps{
		Logger:     slog.New(slog.NewTextHandler(logs, nil)),
		Workspaces: app,
		Authn:      az,
		Experience: svc,
	})
	return expRig{admin: admin, app: app, ws: ws, handler: apicontract.Wrap(t, srv.Handler()), svc: svc, logs: logs}
}

func (r expRig) do(method, path, token string, body io.Reader, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

func (r expRig) post(token string, body []byte) *httptest.ResponseRecorder {
	return r.do(http.MethodPost, "/v1/experience/events", token, bytes.NewReader(body))
}

func expEvents(prefix, run string) []map[string]any {
	return []map[string]any{
		{"schema_version": 1, "client_event_id": prefix + "-start", "run_id": run, "event_type": "run.started", "occurred_at": "2026-11-02T11:00:00Z", "sequence": 0,
			"attributes": map[string]any{"agent_version": "1.0", "active_revision": sha40}},
		{"schema_version": 1, "client_event_id": prefix + "-used", "run_id": run, "event_type": "knowledge.used", "occurred_at": "2026-11-02T11:00:01Z", "sequence": 1,
			"knowledge_refs": []map[string]string{{"uri": "kb://banking/events/movement-lifecycle", "release_sha": sha40}}},
		{"schema_version": 1, "client_event_id": prefix + "-done", "run_id": run, "event_type": "run.completed", "occurred_at": "2026-11-02T11:00:02Z", "sequence": 2,
			"outcome": "success"},
	}
}

func expBatch(events ...map[string]any) []byte {
	out, _ := json.Marshal(map[string]any{"schema_version": 1, "events": events})
	return out
}

type errorBody struct {
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	Error     *string `json:"error"`
	RequestID string  `json:"request_id"`
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	if rec.Code != status || body.Code != code || body.Message == "" || body.Error != nil || body.RequestID == "" {
		t.Fatalf("status %d body %+v, want %d %s", rec.Code, body, status, code)
	}
}

func (r expRig) rows(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE workspace_id=$1", r.ws).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// Test26EDisabledRouteAndAuthorisation: no anonymous ingest, role and actor
// checks, and an explicit documented 503 while ingestion is disabled.
func Test26EDisabledRouteAndAuthorisation(t *testing.T) {
	off := newExpRig(t, config.Experience{})
	body := expBatch(expEvents("d", "run-d")...)
	if rec := off.post("", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", rec.Code)
	}
	decodeError(t, off.post("alice", body), http.StatusServiceUnavailable, "experience_disabled")
	decodeError(t, off.do(http.MethodGet, "/v1/experience/runs", "curator", nil), http.StatusServiceUnavailable, "experience_disabled")
	if off.rows(t, "experience_events") != 0 {
		t.Fatal("disabled ingestion stored rows")
	}

	on := newExpRig(t, config.Experience{Enabled: true})
	decodeError(t, on.post("curator", body), http.StatusForbidden, "forbidden")
	decodeError(t, on.post("reviewer", body), http.StatusForbidden, "forbidden")
	decodeError(t, on.post("legacy", body), http.StatusForbidden, "actor_required")
	rec := on.do(http.MethodPost, "/v1/experience/events?workspace_id=another-workspace", "alice", bytes.NewReader(body))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("workspace mismatch = %d", rec.Code)
	}
	if on.rows(t, "ingestion_receipts") != 0 {
		t.Fatal("refused requests stored receipts")
	}
	// An actor-less token may not read runs either.
	decodeError(t, on.do(http.MethodGet, "/v1/experience/runs", "legacy", nil), http.StatusForbidden, "actor_required")
}

type ingestResponse struct {
	BatchID  string `json:"batch_id"`
	Receipts []struct {
		Index     int    `json:"index"`
		ReceiptID string `json:"receipt_id"`
		EventID   string `json:"event_id"`
		Status    string `json:"status"`
		Reason    string `json:"reason"`
	} `json:"receipts"`
	Counts map[string]int `json:"counts"`
}

func decodeIngest(t *testing.T, rec *httptest.ResponseRecorder) ingestResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out ingestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Test26BHTTPDuplicateAndConflict covers the HTTP side of 26-B.
func Test26BHTTPDuplicateAndConflict(t *testing.T) {
	r := newExpRig(t, config.Experience{Enabled: true})
	events := expEvents("h", "run-h")
	first := decodeIngest(t, r.post("alice", expBatch(events...)))
	if first.Counts["accepted"] != 3 || first.BatchID == "" {
		t.Fatalf("first = %+v", first)
	}
	again := decodeIngest(t, r.post("alice", expBatch(events...)))
	if again.Counts["duplicate"] != 3 {
		t.Fatalf("again = %+v", again)
	}
	for i := range first.Receipts {
		if first.Receipts[i].ReceiptID != again.Receipts[i].ReceiptID {
			t.Fatal("duplicate delivery changed the receipt id")
		}
	}
	changed := expEvents("h", "run-h")
	changed[1]["knowledge_refs"] = []map[string]string{{"uri": "kb://banking/other", "release_sha": sha40}}
	decodeError(t, r.post("alice", expBatch(changed[1])), http.StatusConflict, "idempotency_conflict")
	if r.rows(t, "experience_events") != 3 {
		t.Fatal("a 409 stored an event")
	}
	// The same client_event_id from a different actor is a different key.
	other := decodeIngest(t, r.post("bob", expBatch(expEvents("h", "run-bob")...)))
	if other.Counts["accepted"] != 3 {
		t.Fatalf("other actor = %+v", other)
	}
}

// Test26DHTTPSentinelsNeverLeak: a secret-bearing event is rejected, and the
// sentinel is absent from the response, the server log and the database.
func Test26DHTTPSentinelsNeverLeak(t *testing.T) {
	r := newExpRig(t, config.Experience{Enabled: true, AllowCorrectionText: true})
	events := expEvents("s", "run-s")
	leak := map[string]any{"schema_version": 1, "client_event_id": "s-leak", "run_id": "run-s", "event_type": "human.corrected",
		"occurred_at": "2026-11-02T11:00:03Z", "sequence": 3, "correction_text": "key " + awsSentinel}
	badRun := map[string]any{"schema_version": 1, "client_event_id": "s-run", "run_id": awsSentinel, "event_type": "run.started",
		"occurred_at": "2026-11-02T11:00:03Z", "sequence": 0}
	rec := r.post("alice", expBatch(append(events, leak, badRun)...))
	out := decodeIngest(t, rec)
	if out.Counts["accepted"] != 3 || out.Counts["rejected"] != 2 || out.Receipts[3].Reason != "secret_detected" || out.Receipts[4].Reason != "secret_detected" {
		t.Fatalf("out = %+v", out)
	}
	// A body that is not an envelope at all must not be echoed either.
	garbage := r.post("alice", []byte(`{"events": "`+awsSentinel+`"`))
	decodeError(t, garbage, http.StatusBadRequest, "invalid_batch")
	for name, text := range map[string]string{"response": rec.Body.String() + garbage.Body.String(), "log": r.logs.String()} {
		if strings.Contains(text, awsSentinel) {
			t.Errorf("sentinel leaked into the %s", name)
		}
	}
	for _, table := range []string{"experience_events", "ingestion_receipts", "experience_run_summaries", "audit_events"} {
		var dump string
		if err := r.admin.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT coalesce(string_agg(t::text,' '),'') FROM "+table+" t WHERE workspace_id=$1", r.ws).Scan(&dump)
		}); err != nil || strings.Contains(dump, awsSentinel) {
			t.Errorf("%s: sentinel stored (err=%v)", table, err)
		}
	}
}

// Test26EHTTPBatchLimitsAndQuota: the batch-level failures and their status
// codes. None of them persists anything.
func Test26EHTTPBatchLimitsAndQuota(t *testing.T) {
	r := newExpRig(t, config.Experience{Enabled: true, MaxBatchBytes: 2048, MaxEventsPerBatch: 4, RateEventsPerMinute: 4})
	big := expEvents("big", "run-big")
	big[0]["task_kind"] = strings.Repeat("k", 3000)
	decodeError(t, r.post("alice", expBatch(big...)), http.StatusRequestEntityTooLarge, "payload_too_large")
	// A body with an unknown length is bounded while reading.
	chunked := r.do(http.MethodPost, "/v1/experience/events", "alice", io.MultiReader(strings.NewReader(`{"schema_version":1,"events":[`), strings.NewReader(strings.Repeat(" ", 4096))),
		func(req *http.Request) { req.ContentLength = -1 })
	decodeError(t, chunked, http.StatusRequestEntityTooLarge, "payload_too_large")
	five := append(expEvents("five", "run-five"), expEvents("six", "run-five")[:2]...)
	decodeError(t, r.post("alice", expBatch(five...)), http.StatusBadRequest, "invalid_batch")
	decodeError(t, r.post("alice", []byte(`{"schema_version":2,"events":[]}`)), http.StatusBadRequest, "invalid_batch")
	decodeError(t, r.post("alice", []byte(`not json`)), http.StatusBadRequest, "invalid_batch")
	if r.rows(t, "ingestion_receipts") != 0 {
		t.Fatal("a rejected envelope stored receipts")
	}
	decodeIngest(t, r.post("alice", expBatch(expEvents("q", "run-q")...)))
	limited := r.post("alice", expBatch(expEvents("q2", "run-q2")...))
	decodeError(t, limited, http.StatusTooManyRequests, "rate_limited")
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
	if r.rows(t, "experience_events") != 3 {
		t.Fatal("a 429 stored events")
	}
	// Duplicates do not consume quota, so a client can safely retry.
	if again := decodeIngest(t, r.post("alice", expBatch(expEvents("q", "run-q")...))); again.Counts["duplicate"] != 3 {
		t.Fatalf("retry = %+v", again)
	}
}

// Test26EHTTPCancellationAndStoreFailureAreRetryable: both answer 503 with a
// stable code, store nothing, and the retry with the same IDs is counted once.
func Test26EHTTPCancellationAndStoreFailureAreRetryable(t *testing.T) {
	r := newExpRig(t, config.Experience{Enabled: true})
	body := expBatch(expEvents("c", "run-c")...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := r.do(http.MethodPost, "/v1/experience/events", "alice", bytes.NewReader(body), func(req *http.Request) { *req = *req.WithContext(ctx) })
	// The auth middleware passes the cancelled context through to the service.
	decodeError(t, rec, http.StatusServiceUnavailable, "request_cancelled")
	if r.rows(t, "experience_events") != 0 {
		t.Fatal("cancelled request stored events")
	}
	if got := decodeIngest(t, r.post("alice", body)); got.Counts["accepted"] != 3 {
		t.Fatalf("retry = %+v", got)
	}
	if got := decodeIngest(t, r.post("alice", body)); got.Counts["duplicate"] != 3 || r.rows(t, "experience_events") != 3 {
		t.Fatalf("second retry double counted: %+v", got)
	}

	closed, err := postgres.Open(context.Background(), testutil.AppDSN())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	r.svc.Store.DB = closed
	rec = r.post("alice", body)
	decodeError(t, rec, http.StatusServiceUnavailable, "store_unavailable")
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

// Test26CHTTPRunReadsAreActorScoped: an agent sees only its own runs and
// another actor's run is indistinguishable from a missing one. Summaries carry
// no free text.
func Test26CHTTPRunReadsAreActorScoped(t *testing.T) {
	r := newExpRig(t, config.Experience{Enabled: true, AllowCorrectionText: true})
	decodeIngest(t, r.post("alice", expBatch(expEvents("a", "run-a")...)))
	decodeIngest(t, r.post("bob", expBatch(append(expEvents("b", "run-b"), map[string]any{"schema_version": 1, "client_event_id": "b-fix", "run_id": "run-b",
		"event_type": "human.corrected", "occurred_at": "2026-11-02T11:00:04Z", "sequence": 3, "correction_text": "SENTINEL-CORRECTION text"})...)))
	// Bob cannot attach to Alice's run, and the answer does not reveal it exists.
	intruder := decodeIngest(t, r.post("bob", expBatch(map[string]any{"schema_version": 1, "client_event_id": "x1", "run_id": "run-a",
		"event_type": "run.completed", "occurred_at": "2026-11-02T11:00:05Z", "sequence": 9, "outcome": "failure"})))
	if intruder.Receipts[0].Status != "rejected" || intruder.Receipts[0].Reason != "run_not_available" {
		t.Fatalf("intruder = %+v", intruder.Receipts[0])
	}
	missing := r.do(http.MethodGet, "/v1/experience/runs/run-a", "bob", nil)
	absent := r.do(http.MethodGet, "/v1/experience/runs/run-nobody", "bob", nil)
	if missing.Code != http.StatusNotFound || absent.Code != http.StatusNotFound {
		t.Fatalf("status %d / %d", missing.Code, absent.Code)
	}
	var m, a errorBody
	_ = json.Unmarshal(missing.Body.Bytes(), &m)
	_ = json.Unmarshal(absent.Body.Bytes(), &a)
	if m.Code != a.Code || m.Message != a.Message {
		t.Fatal("not-found responses are distinguishable")
	}
	own := r.do(http.MethodGet, "/v1/experience/runs/run-a", "alice", nil)
	if own.Code != http.StatusOK || !strings.Contains(own.Body.String(), `"outcome":"success"`) || !strings.Contains(own.Body.String(), `"outcome_source":"agent_reported"`) {
		t.Fatalf("own run = %d %s", own.Code, own.Body.String())
	}
	var listed struct {
		Runs []struct {
			RunID string `json:"run_id"`
		} `json:"runs"`
		NextCursor string `json:"next_cursor"`
	}
	list := r.do(http.MethodGet, "/v1/experience/runs", "alice", nil)
	_ = json.Unmarshal(list.Body.Bytes(), &listed)
	if len(listed.Runs) != 1 || listed.Runs[0].RunID != "run-a" {
		t.Fatalf("alice list = %s", list.Body.String())
	}
	// A curator reads the workspace, paged by cursor.
	var seen []string
	cursor := ""
	for page := range 5 {
		path := "/v1/experience/runs?limit=1"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rec := r.do(http.MethodGet, path, "curator", nil)
		listed.Runs, listed.NextCursor = nil, ""
		if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("page %d: %d %s", page, rec.Code, rec.Body.String())
		}
		for _, run := range listed.Runs {
			seen = append(seen, run.RunID)
		}
		if listed.NextCursor == "" || len(listed.Runs) == 0 {
			break
		}
		cursor = listed.NextCursor
	}
	if fmt.Sprint(seen) != "[run-a run-b]" {
		t.Fatalf("curator pages = %v", seen)
	}
	for _, bad := range []string{"cursor=nope", "limit=0", "limit=101", "limit=x"} {
		decodeError(t, r.do(http.MethodGet, "/v1/experience/runs?"+bad, "curator", nil), http.StatusBadRequest, "invalid_request")
	}
	// No route returns correction text or other free text.
	for _, path := range []string{"/v1/experience/runs", "/v1/experience/runs/run-b", "/v1/experience/stats"} {
		if rec := r.do(http.MethodGet, path, "curator", nil); strings.Contains(rec.Body.String(), "SENTINEL-CORRECTION") {
			t.Errorf("%s returned correction text", path)
		}
	}
	// Stats are a curator view of low-cardinality counters.
	decodeError(t, r.do(http.MethodGet, "/v1/experience/stats", "alice", nil), http.StatusForbidden, "forbidden")
	stats := r.do(http.MethodGet, "/v1/experience/stats", "curator", nil)
	var parsed struct {
		Stats struct {
			Events        int            `json:"events"`
			Runs          int            `json:"runs"`
			RunsByOutcome map[string]int `json:"runs_by_outcome"`
		} `json:"stats"`
		Process struct {
			Accepted int `json:"accepted"`
			Rejected int `json:"rejected"`
		} `json:"process_metrics"`
	}
	if err := json.Unmarshal(stats.Body.Bytes(), &parsed); err != nil || stats.Code != http.StatusOK ||
		parsed.Stats.Events != 7 || parsed.Stats.Runs != 2 || parsed.Stats.RunsByOutcome["success"] != 2 || parsed.Stats.RunsByOutcome["unknown"] != 0 ||
		parsed.Process.Accepted != 7 || parsed.Process.Rejected != 1 {
		t.Fatalf("stats = %d %s", stats.Code, stats.Body.String())
	}
}
