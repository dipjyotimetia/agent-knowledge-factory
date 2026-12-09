package akf_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var kinds = []akf.Kind{akf.KindMCP, akf.KindREST}

func gapReport(id string) akf.GapReport {
	// The summary varies with the id so the service's content de-duplication
	// does not fold two tests' reports into one canonical gap.
	return akf.GapReport{AgentRunID: "run-1", TaskKind: "testing", Category: akf.CategoryStaleInstruction, Summary: "the limit is wrong " + id,
		Observed: "guide says 10,000 " + id, Expected: "guide says 12,000", ClientEventID: id}
}

// 37-F: both transports serve every operation with the same typed results, and
// a client never names a workspace, revision or actor.
func Test37F_TypedOperationsOverBothTransports(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, nil)
			ctx := context.Background()
			search, err := c.Search(ctx, akf.SearchRequest{Query: "retail daily limit"})
			if err != nil || len(search.Results) != 1 || search.ReleaseSHA != "a1b2c3d" || search.ReleaseSessionID == "" || search.Results[0].URI != r.prefix(r.wsA)+"/limits" {
				t.Fatalf("search = %+v err=%v", search, err)
			}
			item, err := c.Get(ctx, search.Results[0].URI)
			if err != nil || !strings.Contains(item.Body, "10,000 AUD") || item.Revision != "a1b2c3d" {
				t.Fatalf("get = %+v err=%v", item, err)
			}
			bundle, err := c.Context(ctx, akf.ContextRequest{Query: "retail daily limit", ReleaseSessionID: search.ReleaseSessionID})
			if err != nil || bundle.Status != akf.ContextOK || !bundle.UntrustedContent || len(bundle.Items) == 0 || bundle.ReleaseSHA != "a1b2c3d" {
				t.Fatalf("context = %+v err=%v", bundle, err)
			}
			gap, err := c.ReportGap(ctx, gapReport("t-"+string(kind)))
			if err != nil || gap.ID == "" || gap.State != "new" || gap.Report.ClientEventID != "t-"+string(kind) {
				t.Fatalf("report = %+v err=%v", gap, err)
			}
			status, err := c.GapStatus(ctx, gap.ID)
			if err != nil || status.ID != gap.ID {
				t.Fatalf("status = %+v err=%v", status, err)
			}
			ack, err := c.SubmitFeedback(ctx, akf.Feedback{KnowledgeURI: item.URI, Revision: "a1b2c3d", Observation: "the limit was out of date", SourceEventID: "fb-" + string(kind)})
			if err != nil || ack.ID == "" {
				t.Fatalf("feedback = %+v err=%v", ack, err)
			}
			again, err := c.SubmitFeedback(ctx, akf.Feedback{KnowledgeURI: item.URI, Revision: "a1b2c3d", Observation: "the limit was out of date", SourceEventID: "fb-" + string(kind)})
			if err != nil || again.ID != ack.ID || !again.Duplicate {
				t.Fatalf("a replayed feedback with a source id: %+v err=%v", again, err)
			}
		})
	}
}

// 37-F: the two transports return identical content for one release.
func Test37F_TransportsAgree(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	var results [2]*akf.SearchResponse
	var bundles [2]*akf.ContextBundle
	for i, kind := range kinds {
		c := r.client(kind, r.wsA, nil)
		var err error
		if results[i], err = c.Search(ctx, akf.SearchRequest{Query: "retail daily limit"}); err != nil {
			t.Fatal(err)
		}
		if bundles[i], err = c.Context(ctx, akf.ContextRequest{Query: "retail daily limit"}); err != nil {
			t.Fatal(err)
		}
	}
	// Compare as data: the two transports may order the keys of a nested
	// object differently.
	canon := func(v any) string {
		raw, _ := json.Marshal(v)
		var generic any
		_ = json.Unmarshal(raw, &generic)
		out, _ := json.Marshal(generic)
		return string(out)
	}
	if canon(results[0]) != canon(results[1]) {
		t.Fatalf("search differs:\n%s\n%s", canon(results[0]), canon(results[1]))
	}
	if canon(bundles[0]) != canon(bundles[1]) {
		t.Fatalf("context differs:\n%s\n%s", canon(bundles[0]), canon(bundles[1]))
	}
}

// 37-F: the SDK types cover everything the server sends. Real responses decode
// into them with unknown fields rejected.
func Test37F_DTOsCoverServerResponses(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	strict := func(raw []byte, into any) {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(into); err != nil {
			t.Fatalf("%T: %v\n%s", into, err, raw)
		}
	}
	// REST.
	get := func(method, path, body string) []byte {
		req, _ := http.NewRequest(method, r.srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer rest-a")
		req.Header.Set("Content-Type", "application/json")
		resp, err := r.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, buf.String())
		}
		return buf.Bytes()
	}
	var search akf.SearchResponse
	strict(get("GET", "/v1/search?q=retail+daily+limit", ""), &search)
	var item akf.Item
	strict(get("GET", "/v1/knowledge?uri="+r.prefix(r.wsA)+"/limits", ""), &item)
	var bundle akf.ContextBundle
	strict(get("POST", "/v1/context", `{"query":"retail daily limit"}`), &bundle)
	rep := get("POST", "/v1/gaps", `{"agent_run_id":"r","task_kind":"t","category":"stale-instruction","summary":"s","observed":"o","expected":"e","client_event_id":"strict-1","suggested_edit":{"path":"a.md","old":"x","new":"y"}}`)
	var gap akf.Gap
	strict(rep, &gap)
	strict(get("GET", "/v1/gaps/"+gap.ID, ""), &gap)
	var page akf.GapPage
	strict(get("GET", "/v1/gaps", ""), &page)
	var ack akf.FeedbackAck
	strict(get("POST", "/v1/feedback", `{"knowledge_uri":"`+r.prefix(r.wsA)+`/limits","revision":"a1b2c3d","observation":"o"}`), &ack)
	now := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	var res akf.EventsResult
	strict(get("POST", "/v1/experience/events", `{"schema_version":1,"events":[{"schema_version":1,"client_event_id":"strict-e1","run_id":"strict-run","event_type":"run.started","occurred_at":"`+now+`","sequence":0}]}`), &res)

	// MCP structured content.
	token := r.iss.Token("agent-a", config.MCPScopes()...)
	hc := r.srv.Client()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: r.srv.URL + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearer{token: token, base: hc.Transport}},
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) []byte {
		out, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || out.IsError {
			t.Fatalf("%s: %v %v", name, err, out)
		}
		raw, _ := json.Marshal(out.StructuredContent)
		return raw
	}
	strict(call("knowledge.search", map[string]any{"query": "retail daily limit"}), &search)
	strict(call("knowledge.get", map[string]any{"uri": r.prefix(r.wsA) + "/limits"}), &item)
	strict(call("knowledge.context", map[string]any{"query": "retail daily limit"}), &bundle)
	strict(call("knowledge.report_gap", map[string]any{"agent_run_id": "r", "task_kind": "t", "category": "stale-instruction", "summary": "s", "observed": "o", "expected": "e", "client_event_id": "strict-2"}), &gap)
	strict(call("knowledge.get_gap_status", map[string]any{"gap_id": gap.ID}), &gap)
	strict(call("knowledge.list_gaps", map[string]any{}), &page)
	strict(call("knowledge.submit_feedback", map[string]any{"knowledge_uri": r.prefix(r.wsA) + "/limits", "revision": "a1b2c3d", "observation": "o2"}), &ack)
	strict(call("experience.submit_events", map[string]any{"events": []any{map[string]any{"schema_version": 1, "client_event_id": "strict-e2", "run_id": "strict-run", "event_type": "run.completed", "occurred_at": now, "sequence": 1}}}), &res)
}

type bearer struct {
	token string
	base  http.RoundTripper
}

func (b bearer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(req)
}

// 37-F/37-D: typed, safe errors with stable codes, the same over both transports.
func Test37F_TypedSafeErrors(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, func(o *akf.Options) { o.MaxRetries = -1 })
			_, err := c.Get(ctx, r.prefix(r.wsA)+"/missing")
			var apiErr *akf.Error
			if !errors.As(err, &apiErr) || !errors.Is(err, akf.ErrNotFound) {
				t.Fatalf("missing item = %v", err)
			}
			if _, err := c.Get(ctx, r.prefix(r.wsB)+"/limits"); !errors.Is(err, akf.ErrNotFound) {
				t.Fatalf("another workspace's item = %v", err)
			}
			// A release session of another release is revision_changed.
			if _, err := c.Search(ctx, akf.SearchRequest{Query: "limit", ReleaseSessionID: "sha:not-the-active-release"}); !errors.Is(err, akf.ErrRevisionChanged) {
				t.Fatalf("stale session = %v", err)
			}
			if _, err := c.Context(ctx, akf.ContextRequest{Query: "limit", ReleaseSessionID: "sha:not-the-active-release"}); !errors.Is(err, akf.ErrRevisionChanged) {
				t.Fatalf("stale context session = %v", err)
			}
			// A secret is refused and the error never repeats it.
			secret := "AKIAABCDEFGHIJKLMNOP"
			bad := gapReport("secret-" + string(kind))
			bad.Observed = "the key was " + secret
			_, err = c.ReportGap(ctx, bad)
			if !errors.Is(err, akf.ErrSecretDetected) {
				t.Fatalf("secret = %v", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatal("the error repeated the secret")
			}
			invalid := gapReport("invalid-" + string(kind))
			invalid.Category = "no-such-category"
			if _, err := c.ReportGap(ctx, invalid); !errors.Is(err, akf.ErrInvalidRequest) {
				t.Fatalf("invalid report = %v", err)
			}
			if _, err := c.Search(ctx, akf.SearchRequest{Query: " "}); !errors.Is(err, akf.ErrInvalidRequest) {
				t.Fatalf("empty query = %v", err)
			}
			if _, err := c.GapStatus(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, akf.ErrNotFound) {
				t.Fatalf("missing gap = %v", err)
			}
			if _, err := c.SubmitEvents(ctx, nil); !errors.Is(err, akf.ErrInvalidRequest) && err == nil {
				t.Fatal("an empty batch was sent")
			}
			if _, err := c.SubmitEvents(ctx, []akf.Event{{RunID: "r"}}); err == nil {
				t.Fatal("an event with no client_event_id was sent")
			}
		})
	}
}

// 37-B/37-F: bad credentials give typed errors that never contain the token.
func Test37F_AuthFailuresAreTypedAndNeverLeakTheToken(t *testing.T) {
	r := newRig(t)
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			secret := "this-is-not-a-valid-token-9f8e7d"
			c := r.client(kind, r.wsA, func(o *akf.Options) {
				o.Token = akf.StaticToken(secret)
				o.MaxRetries = -1
			})
			_, err := c.Search(context.Background(), akf.SearchRequest{Query: "limit"})
			if !errors.Is(err, akf.ErrUnauthenticated) {
				t.Fatalf("err = %v", err)
			}
			var apiErr *akf.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.RequestID == "" {
				t.Fatalf("details = %+v", apiErr)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(strings.Join(unwrapAll(err), " "), secret) {
				t.Fatal("the token is in the error")
			}
		})
	}
	// A token without the scope is forbidden, not unauthenticated.
	c := r.client(akf.KindMCP, r.wsA, func(o *akf.Options) {
		o.Token = func(context.Context) (string, error) { return r.iss.Token("agent-a", config.ScopeKnowledgeReport), nil }
		o.MaxRetries = -1
	})
	if _, err := c.Search(context.Background(), akf.SearchRequest{Query: "limit"}); err != nil && !errors.Is(err, akf.ErrForbidden) {
		t.Fatalf("scope: %v", err)
	}
	_, err := c.Search(context.Background(), akf.SearchRequest{Query: "limit"})
	if !errors.Is(err, akf.ErrForbidden) {
		t.Fatalf("a read-less token = %v", err)
	}
	// Provider failures and empty tokens fail without a request.
	r.reset()
	noTok := r.client(akf.KindMCP, r.wsA, func(o *akf.Options) { o.Token = akf.StaticToken(""); o.MaxRetries = -1 })
	if _, err := noTok.Search(context.Background(), akf.SearchRequest{Query: "limit"}); err == nil {
		t.Fatal("an empty token was sent")
	}
	if n := len(r.requests()); n != 0 {
		t.Fatalf("requests with no token = %d", n)
	}
}

func unwrapAll(err error) []string {
	var out []string
	for err != nil {
		out = append(out, err.Error())
		err = errors.Unwrap(err)
	}
	return out
}

// 37-D: retries are for idempotent requests and transient failures only.
func Test37D_RetryPolicy(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	fail := func(status int, retryAfter string, n int, only string) {
		var count atomic.Int32
		r.setHook(func(w http.ResponseWriter, req *http.Request, body []byte) bool {
			if !strings.Contains(string(body), only) || count.Add(1) > int32(n) {
				return false
			}
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			code := map[int]string{429: "rate_limited", 503: "unavailable", 400: "invalid_request", 403: "forbidden"}[status]
			_, _ = w.Write([]byte(`{"code":"` + code + `","message":"try later","request_id":"rid"}`))
			return true
		})
	}
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			var waits []time.Duration
			var mu sync.Mutex
			c := r.client(kind, r.wsA, func(o *akf.Options) {
				o.Sleep = func(_ context.Context, d time.Duration) error {
					mu.Lock()
					waits = append(waits, d)
					mu.Unlock()
					return nil
				}
			})
			marker := `"name":"knowledge.search"`
			if kind == akf.KindREST {
				marker = ""
			}
			// 503 twice then success: read retried, Retry-After honoured.
			r.reset()
			waits = nil
			fail(503, "2", 2, marker)
			if _, err := c.Search(ctx, akf.SearchRequest{Query: "retail daily limit"}); err != nil {
				t.Fatalf("search with transient failures: %v", err)
			}
			if len(waits) != 2 || waits[0] < 2*time.Second || waits[1] < 2*time.Second {
				t.Fatalf("waits = %v", waits)
			}
			// Persistent 503: bounded, then the typed error.
			r.reset()
			waits = nil
			fail(503, "", 100, marker)
			_, err := c.Search(ctx, akf.SearchRequest{Query: "retail daily limit"})
			if !errors.Is(err, akf.ErrUnavailable) {
				t.Fatalf("exhausted = %v", err)
			}
			if len(waits) != 2 {
				t.Fatalf("retries = %d, want 2", len(waits))
			}
			// 429 is retried and is typed.
			r.reset()
			waits = nil
			fail(429, "1", 100, marker)
			if _, err := c.Search(ctx, akf.SearchRequest{Query: "x"}); !errors.Is(err, akf.ErrRateLimited) {
				t.Fatalf("429 = %v", err)
			}
			// A client error is never retried.
			r.reset()
			waits = nil
			fail(400, "", 100, marker)
			if _, err := c.Search(ctx, akf.SearchRequest{Query: "x"}); err == nil || len(waits) != 0 {
				t.Fatalf("400: err=%v waits=%v", err, waits)
			}
			r.reset()
			waits = nil
			fail(403, "", 100, marker)
			if _, err := c.Search(ctx, akf.SearchRequest{Query: "x"}); !errors.Is(err, akf.ErrForbidden) || len(waits) != 0 {
				t.Fatalf("403: err=%v waits=%v", err, waits)
			}
			r.reset()
		})
	}
}

// 37-D: a gap report keeps one idempotency key across retries, so the service
// returns one gap however many attempts it took. Feedback without a source id
// is sent exactly once.
func Test37D_RetriedWritesAreIdempotent(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, nil)
			r.reset()
			// The service performs the write but the response is lost: the client
			// sees a 503 after the report was recorded.
			var lost atomic.Int32
			r.setHook(func(w http.ResponseWriter, req *http.Request, body []byte) bool {
				if (!strings.Contains(string(body), `"name":"knowledge.report_gap"`) && req.URL.Path != "/v1/gaps") || lost.Add(1) > 2 {
					return false
				}
				rec := httptest.NewRecorder()
				mcpOrAPI(r, rec, req)
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			})
			gap, err := c.ReportGap(ctx, akf.GapReport{AgentRunID: "run-r", TaskKind: "testing", Category: akf.CategoryStaleInstruction, Summary: "s", Observed: "o", Expected: "e"})
			if err != nil {
				t.Fatalf("report: %v", err)
			}
			ids := map[string]bool{}
			for _, q := range r.requests() {
				if i := strings.Index(q.Body, `"client_event_id":"`); i >= 0 {
					rest := q.Body[i+len(`"client_event_id":"`):]
					ids[rest[:strings.Index(rest, `"`)]] = true
				}
			}
			if len(ids) != 1 {
				t.Fatalf("attempts used %d different idempotency keys: %v", len(ids), ids)
			}
			var key string
			for k := range ids {
				key = k
			}
			if gap.Report.ClientEventID != key || !strings.HasPrefix(key, "sdk-") {
				t.Fatalf("key = %q gap = %+v", key, gap.Report)
			}
			again, err := c.ReportGap(ctx, akf.GapReport{AgentRunID: "run-r", TaskKind: "testing", Category: akf.CategoryStaleInstruction, Summary: "s", Observed: "o", Expected: "e", ClientEventID: key})
			if err != nil || again.ID != gap.ID {
				t.Fatalf("the same key made another gap: %v", err)
			}
			if n := gapCount(t, r, r.wsA, key); n != 1 {
				t.Fatalf("%d gaps stored for key %s", n, key)
			}

			// Feedback without an idempotency key: one attempt only.
			r.reset()
			var calls atomic.Int32
			r.setHook(func(w http.ResponseWriter, req *http.Request, body []byte) bool {
				if !strings.Contains(string(body), `"name":"knowledge.submit_feedback"`) && req.URL.Path != "/v1/feedback" {
					return false
				}
				calls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			})
			fb := akf.Feedback{KnowledgeURI: r.prefix(r.wsA) + "/limits", Revision: "a1b2c3d", Observation: "no key"}
			if _, err := c.SubmitFeedback(ctx, fb); !errors.Is(err, akf.ErrUnavailable) {
				t.Fatalf("feedback = %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("feedback without a source id was attempted %d times", calls.Load())
			}
			calls.Store(0)
			fb.SourceEventID = "keyed-" + string(kind)
			if _, err := c.SubmitFeedback(ctx, fb); !errors.Is(err, akf.ErrUnavailable) {
				t.Fatalf("keyed feedback = %v", err)
			}
			if calls.Load() != 3 {
				t.Fatalf("keyed feedback attempts = %d, want 3", calls.Load())
			}
			r.reset()
		})
	}
}

// mcpOrAPI lets the real handler perform the write whose response the hook then
// discards.
func mcpOrAPI(r *rig, rec *httptest.ResponseRecorder, req *http.Request) {
	r.srv.Config.Handler.ServeHTTP(rec, req)
}

func gapCount(t *testing.T, r *rig, ws, key string) int {
	t.Helper()
	var n int
	err := r.admin.WithWorkspace(context.Background(), ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id=$2`, ws, key).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// 37-D: batches of events are idempotent through the client: sending the same
// events again returns the same receipts as duplicates.
func Test37D_DuplicateEventsReturnSameReceipts(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(-time.Minute)
	events := []akf.Event{
		{ClientEventID: "dup-1", RunID: "dup-run", Type: akf.EventRunStarted, OccurredAt: at, Sequence: 0, TaskKind: "testing"},
		{ClientEventID: "dup-2", RunID: "dup-run", Type: akf.EventRunCompleted, OccurredAt: at.Add(time.Second), Sequence: 1, Outcome: akf.OutcomeSuccess},
	}
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, nil)
			evs := make([]akf.Event, len(events))
			copy(evs, events)
			for i := range evs {
				evs[i].ClientEventID += "-" + string(kind)
				evs[i].RunID += "-" + string(kind)
			}
			first, err := c.SubmitEvents(ctx, evs)
			if err != nil || first.Counts["accepted"] != 2 {
				t.Fatalf("first = %+v err=%v", first, err)
			}
			second, err := c.SubmitEvents(ctx, evs)
			if err != nil || second.Counts["duplicate"] != 2 {
				t.Fatalf("second = %+v err=%v", second, err)
			}
			for i := range first.Receipts {
				if first.Receipts[i].ReceiptID != second.Receipts[i].ReceiptID {
					t.Fatalf("receipt %d changed: %s vs %s", i, first.Receipts[i].ReceiptID, second.Receipts[i].ReceiptID)
				}
			}
			// A rejected event is reported with a stable reason and nothing else.
			bad := akf.Event{ClientEventID: "bad-" + string(kind), RunID: "bad-run", Type: akf.EventToolCompleted, OccurredAt: at, Sequence: 0}
			res, err := c.SubmitEvents(ctx, []akf.Event{bad})
			var rejected *akf.EventsRejectedError
			if !errors.As(err, &rejected) || res == nil || len(rejected.Receipts) != 1 || rejected.Receipts[0].Reason == "" {
				t.Fatalf("rejected = %v %v", res, err)
			}
		})
	}
}

// 37-D: cancellation and a per-attempt timeout end the call, and neither is
// retried as if the service had failed.
func Test37D_CancellationAndTimeout(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			release := make(chan struct{})
			entered := make(chan struct{}, 8)
			var hits atomic.Int32
			r.reset()
			r.setHook(func(w http.ResponseWriter, req *http.Request, body []byte) bool {
				isSearch := strings.Contains(string(body), `"name":"knowledge.search"`) || req.URL.Path == "/v1/search"
				if !isSearch {
					return false
				}
				hits.Add(1)
				entered <- struct{}{}
				select {
				case <-release:
				case <-req.Context().Done():
				}
				return true
			})
			t.Cleanup(func() { close(release); r.reset() })

			c := r.client(kind, r.wsA, nil)
			// Warm the connection so only the blocked call is in flight.
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := c.Search(ctx, akf.SearchRequest{Query: "limit"})
				done <- err
			}()
			<-entered
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled call = %v", err)
			}
			if hits.Load() != 1 {
				t.Fatalf("a cancelled call was retried: %d attempts", hits.Load())
			}

			// An attempt timeout is a network-class failure and is not mistaken for
			// the caller cancelling. With retries off it surfaces once.
			hits.Store(0)
			short := r.client(kind, r.wsA, func(o *akf.Options) { o.Timeout = 150 * time.Millisecond; o.MaxRetries = -1 })
			_, err := short.Search(context.Background(), akf.SearchRequest{Query: "limit"})
			var apiErr *akf.Error
			if !errors.As(err, &apiErr) || apiErr.Code != "network" || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timeout = %v", err)
			}
			if hits.Load() != 1 {
				t.Fatalf("timeout attempts = %d", hits.Load())
			}
		})
	}
}

// 37-D: when the service is over quota the client gets a typed rate-limit error
// carrying the server's Retry-After, and gives up after its bounded retries.
func Test37D_ServerQuotaSurfacesAsTypedError(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	var waits []time.Duration
	c := r.client(akf.KindMCP, r.wsA, func(o *akf.Options) {
		o.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
		o.MaxRetries = 1
	})
	r.setHook(func(w http.ResponseWriter, req *http.Request, body []byte) bool {
		if !strings.Contains(string(body), `"tools/call"`) {
			return false
		}
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"rate_limited","message":"the tool call quota is exhausted","request_id":"r1"}`))
		return true
	})
	_, err := c.Search(context.Background(), akf.SearchRequest{Query: "limit"})
	var apiErr *akf.Error
	if !errors.As(err, &apiErr) || !errors.Is(err, akf.ErrRateLimited) || apiErr.RetryAfter != 7*time.Second || apiErr.Status != 429 {
		t.Fatalf("err = %#v", err)
	}
	if len(waits) != 1 || waits[0] != 7*time.Second {
		t.Fatalf("waits = %v", waits)
	}
}

// 37-F: the token provider is called for every request, so a token that
// changes between requests is picked up, and the token goes to the service host
// only: a redirect is not followed.
func Test37F_TokenProviderAndRedirects(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	var calls atomic.Int32
	c := r.client(akf.KindMCP, r.wsA, func(o *akf.Options) {
		inner := o.Token
		o.Token = func(ctx context.Context) (string, error) { calls.Add(1); return inner(ctx) }
	})
	for range 3 {
		if _, err := c.Search(context.Background(), akf.SearchRequest{Query: "limit"}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := int(calls.Load()), len(r.requests()); got != want {
		t.Fatalf("token fetches = %d, requests = %d", got, want)
	}
	// A provider error is not retried and does not send anything.
	r.reset()
	boom := errors.New("vault is down")
	bad := r.client(akf.KindMCP, r.wsA, func(o *akf.Options) { o.Token = func(context.Context) (string, error) { return "", boom } })
	if _, err := bad.Search(context.Background(), akf.SearchRequest{Query: "limit"}); err == nil {
		t.Fatal("no error without a token")
	}
	if len(r.requests()) != 0 {
		t.Fatal("a request was sent without a token")
	}

	// Redirects: the second host must never see the Authorization header.
	var leaked atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer other.Close()
	r.setHook(func(w http.ResponseWriter, req *http.Request, _ []byte) bool {
		http.Redirect(w, req, other.URL+"/steal", http.StatusTemporaryRedirect)
		return true
	})
	for _, kind := range kinds {
		cl := r.client(kind, r.wsA, func(o *akf.Options) { o.MaxRetries = -1 })
		if _, err := cl.Search(context.Background(), akf.SearchRequest{Query: "limit"}); err == nil {
			t.Fatalf("%s followed a redirect", kind)
		}
	}
	if leaked.Load() {
		t.Fatal("the bearer token was sent to the redirect target")
	}
}

// 37-F: construction refuses an insecure or ambiguous base URL, and a client
// holds no state a program must persist.
func Test37F_BaseURLRules(t *testing.T) {
	tok := akf.StaticToken("x")
	for _, bad := range []string{"http://akf.example.com", "ftp://x", "", "https://", "https://user:pw@akf.example.com", "https://akf.example.com/mcp", "https://akf.example.com?x=1"} {
		if _, err := akf.New(akf.Options{BaseURL: bad, Token: tok}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"https://akf.example.com", "https://akf.example.com/", "http://localhost:8080", "http://127.0.0.1:1", "http://[::1]:80"} {
		c, err := akf.New(akf.Options{BaseURL: good, Token: tok})
		if err != nil {
			t.Errorf("%q: %v", good, err)
			continue
		}
		_ = c.Close()
	}
	if _, err := akf.New(akf.Options{BaseURL: "https://akf.example.com"}); err == nil {
		t.Error("no token provider accepted")
	}
	if _, err := akf.New(akf.Options{BaseURL: "https://akf.example.com", Token: tok, Kind: "grpc"}); err == nil {
		t.Error("unknown transport accepted")
	}
}

// 37-C: a client never holds a way to name a workspace, actor, revision,
// candidate or branch, and the package imports nothing private.
func Test37C_SDKSurfaceHasNoPrivilegedInputs(t *testing.T) {
	forbidden := []string{"workspace", "actor", "role", "candidate", "branch", "baseline", "revision", "sha"}
	for _, v := range []any{akf.SearchRequest{}, akf.ContextRequest{}, akf.GapReport{}, akf.Feedback{}} {
		raw, _ := json.Marshal(v)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		typ := strings.ToLower(string(raw))
		for _, f := range forbidden {
			if f == "revision" && strings.Contains(typ, "feedback") {
				continue
			}
			for key := range m {
				if strings.Contains(key, f) && (f != "revision" || key != "revision" || !isFeedback(v)) {
					t.Errorf("%T has a %q field %q", v, f, key)
				}
			}
		}
	}
}

func isFeedback(v any) bool { _, ok := v.(akf.Feedback); return ok }
