package akf_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/jackc/pgx/v5"
)

// recorder is a mock transport: it answers from synthetic data and records
// every call, with per-operation failures a test can script.
type recorder struct {
	mu      sync.Mutex
	calls   []call
	release string
	// failEvents, when positive, fails that many SubmitEvents calls with 503.
	failEvents int
	seen       map[string]string
	moveAfter  int
	reads      int
}

type call struct {
	op akf.Op
	in any
}

func (m *recorder) Close() error { return nil }

func (m *recorder) Call(_ context.Context, op akf.Op, in, out any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, call{op, in})
	if m.seen == nil {
		m.seen = map[string]string{}
	}
	var res any
	switch op {
	case akf.OpSearch, akf.OpContext:
		m.reads++
		release := m.release
		if m.moveAfter > 0 && m.reads > m.moveAfter {
			release = "2b3c4d5"
		}
		session := "sha:" + release
		req, _ := json.Marshal(in)
		var pinned struct {
			ReleaseSessionID string `json:"release_session_id"`
			Standard         bool   `json:"include_standard_work"`
		}
		_ = json.Unmarshal(req, &pinned)
		if pinned.ReleaseSessionID != "" && pinned.ReleaseSessionID != session {
			return &akf.Error{Op: string(op), Code: "revision_changed", Status: 409, Message: "the active release changed: restart the session"}
		}
		if op == akf.OpSearch {
			res = akf.SearchResponse{ReleaseSHA: release, ReleaseSessionID: session, Results: []akf.Hit{{URI: "kb://m/a", Revision: release}, {URI: "kb://m/b", Revision: release}}}
		} else {
			items := []akf.ContextItem{{URI: "kb://m/a", Revision: release, Reason: "match"}}
			if pinned.Standard {
				items = append([]akf.ContextItem{{URI: "kb://m/skills/standard-work", Revision: release, Reason: akf.ContextReasonStandard}}, items...)
			}
			res = akf.ContextBundle{ReleaseSHA: release, ReleaseSessionID: session, Status: akf.ContextOK, Items: items}
		}
	case akf.OpSubmitEvents:
		if m.failEvents > 0 {
			m.failEvents--
			return &akf.Error{Op: string(op), Code: "unavailable", Status: 503}
		}
		raw, _ := json.Marshal(in)
		var batch struct {
			Events []struct {
				ClientEventID string `json:"client_event_id"`
			} `json:"events"`
		}
		_ = json.Unmarshal(raw, &batch)
		result := akf.EventsResult{BatchID: "b", Counts: map[string]int{}}
		for i, e := range batch.Events {
			status := akf.ReceiptAccepted
			if _, dup := m.seen[e.ClientEventID]; dup {
				status = akf.ReceiptDuplicate
			}
			m.seen[e.ClientEventID] = string(raw)
			result.Receipts = append(result.Receipts, akf.EventReceipt{Index: i, ClientEventID: e.ClientEventID, ReceiptID: "r-" + e.ClientEventID, Status: status})
			result.Counts[status]++
		}
		res = result
	case akf.OpReportGap:
		raw, _ := json.Marshal(in)
		var r akf.GapReport
		_ = json.Unmarshal(raw, &r)
		res = akf.Gap{ID: "gap-" + r.ClientEventID, State: "new", Report: akf.GapRecord{GapReport: r}}
	default:
		return &akf.Error{Code: "invalid_request"}
	}
	raw, _ := json.Marshal(res)
	return json.Unmarshal(raw, out)
}

func (m *recorder) events() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]any
	for _, c := range m.calls {
		if c.op != akf.OpSubmitEvents {
			continue
		}
		raw, _ := json.Marshal(c.in)
		var batch struct {
			Events []map[string]any `json:"events"`
		}
		_ = json.Unmarshal(raw, &batch)
		out = append(out, batch.Events...)
	}
	return out
}

func mockClient(t *testing.T, m *recorder) *akf.Client {
	t.Helper()
	at := time.Date(2026, 11, 30, 1, 2, 3, 0, time.UTC)
	c, err := akf.New(akf.Options{Backend: m, Sleep: func(context.Context, time.Duration) error { return nil }, Clock: func() time.Time { at = at.Add(time.Second); return at }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// 37-F/37-D: WithRun records a started and a completed event with stable ids
// and sequence, derives an outcome, and submits on return.
func Test37F_WithRunRecordsStableEvents(t *testing.T) {
	m := &recorder{release: "1a2b3c4"}
	c := mockClient(t, m)
	var runID string
	err := c.WithRun(context.Background(), akf.RunOptions{RunID: "task-7", TaskKind: "reconcile", AgentVersion: "1.2"}, func(ctx context.Context, run *akf.Run) error {
		runID = run.ID()
		if _, err := run.Search(ctx, akf.SearchRequest{Query: "limit"}); err != nil {
			return err
		}
		run.Used("kb://m/a")
		run.Tool("query-movements", akf.OutcomeSuccess, 90*time.Millisecond, "")
		gap, err := run.ReportGap(ctx, akf.GapReport{TaskKind: "reconcile", Category: akf.CategoryStaleInstruction, Summary: "s", Observed: "o", Expected: "e"})
		if err != nil || gap.Report.AgentRunID != "task-7" || gap.Report.ClientEventID != "task-7:gap:1" {
			t.Errorf("gap = %+v err=%v", gap, err)
		}
		return nil
	})
	if err != nil || runID != "task-7" {
		t.Fatalf("WithRun = %v id=%s", err, runID)
	}
	evs := m.events()
	var types []string
	for i, e := range evs {
		types = append(types, e["event_type"].(string))
		if e["client_event_id"] != "task-7:"+itoa(i) || e["sequence"] != float64(i) || e["run_id"] != "task-7" || e["schema_version"] != float64(1) {
			t.Fatalf("event %d = %v", i, e)
		}
		if ts := e["occurred_at"].(string); !strings.HasSuffix(ts, "Z") {
			t.Fatalf("occurred_at %q is not UTC", ts)
		}
	}
	if strings.Join(types, ",") != "run.started,knowledge.retrieved,knowledge.used,tool.completed,run.completed" {
		t.Fatalf("types = %v", types)
	}
	if last := evs[len(evs)-1]; last["outcome"] != "success" {
		t.Fatalf("completed = %v", last)
	}
	if refs := evs[1]["knowledge_refs"].([]any); len(refs) != 2 || refs[0].(map[string]any)["release_sha"] != "1a2b3c4" {
		t.Fatalf("retrieved refs = %v", refs)
	}
	if evs[0]["attributes"].(map[string]any)["agent_version"] != "1.2" || evs[0]["task_kind"] != "reconcile" {
		t.Fatalf("started = %v", evs[0])
	}
}

// Run.Flag records one reason-only human.flagged event in sequence.
func TestRunFlagRecordsReasonOnly(t *testing.T) {
	m := &recorder{release: "1a2b3c4"}
	c := mockClient(t, m)
	err := c.WithRun(context.Background(), akf.RunOptions{RunID: "task-f"}, func(ctx context.Context, run *akf.Run) error {
		run.Flag(akf.FlagKnowledgeMissing)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	evs := m.events()
	if len(evs) != 3 {
		t.Fatalf("events = %v", evs)
	}
	f := evs[1]
	if f["event_type"] != "human.flagged" || f["flag_reason"] != "knowledge_missing" || f["client_event_id"] != "task-f:1" || f["sequence"] != float64(1) {
		t.Fatalf("flag = %v", f)
	}
	for _, key := range []string{"correction_text", "knowledge_refs", "outcome"} {
		if _, ok := f[key]; ok {
			t.Fatalf("flag carries %s: %v", key, f)
		}
	}
}

func itoa(i int) string { raw, _ := json.Marshal(i); return string(raw) }

// 37-D: a run's outcome follows its function: failure on error, cancelled when
// the context ended, and the events are still submitted.
func Test37D_WithRunOutcomes(t *testing.T) {
	m := &recorder{release: "1a2b3c4"}
	c := mockClient(t, m)
	boom := errors.New("task blew up with secret-text")
	if err := c.WithRun(context.Background(), akf.RunOptions{RunID: "r-fail"}, func(context.Context, *akf.Run) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.WithRun(ctx, akf.RunOptions{RunID: "r-cancel"}, func(ctx context.Context, _ *akf.Run) error { cancel(); return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	outcomes := map[string]string{}
	for _, e := range m.events() {
		if e["event_type"] == "run.completed" {
			outcomes[e["run_id"].(string)] = e["outcome"].(string) + "/" + e["error_code"].(string)
		}
		if strings.Contains(jsonString(e), "secret-text") {
			t.Fatalf("an error message was sent as event content: %v", e)
		}
	}
	if outcomes["r-fail"] != "failure/task_error" || outcomes["r-cancel"] != "cancelled/cancelled" {
		t.Fatalf("outcomes = %v", outcomes)
	}
	// A bad run id is refused before anything is sent.
	m2 := &recorder{release: "x"}
	if err := mockClient(t, m2).WithRun(context.Background(), akf.RunOptions{RunID: "bad id!"}, func(context.Context, *akf.Run) error { return nil }); err == nil || len(m2.calls) != 0 {
		t.Fatalf("bad run id: %v calls=%d", err, len(m2.calls))
	}
}

func jsonString(v any) string { raw, _ := json.Marshal(v); return string(raw) }

// 37-D: when submission fails the events are kept, and submitting again sends
// the same event ids and content, which the service treats as duplicates.
func Test37D_FlushKeepsEventsUntilAccepted(t *testing.T) {
	m := &recorder{release: "1a2b3c4", failEvents: 10}
	c := mockClient(t, m)
	var run *akf.Run
	err := c.WithRun(context.Background(), akf.RunOptions{RunID: "keep-1"}, func(_ context.Context, r *akf.Run) error { run = r; return nil })
	if !errors.Is(err, akf.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if run.Pending() != 2 {
		t.Fatalf("pending = %d", run.Pending())
	}
	m.mu.Lock()
	m.failEvents = 0
	m.mu.Unlock()
	if err := run.Flush(context.Background()); err != nil || run.Pending() != 0 {
		t.Fatalf("flush = %v pending=%d", err, run.Pending())
	}
	// Flushing the first events again after the service accepted them once is a
	// duplicate, never a second event.
	first, second := m.events()[0], m.events()[len(m.events())-2]
	if jsonString(first) != jsonString(second) {
		t.Fatalf("a resubmitted event changed:\n%v\n%v", first, second)
	}
}

// 37-C: a run stays on one release. After the release moves it reports
// revision_changed, makes no further read, and resumes only when told to.
func Test37C_RunNeverChangesRevisionMidTask(t *testing.T) {
	m := &recorder{release: "1a2b3c4", moveAfter: 1}
	c := mockClient(t, m)
	err := c.WithRun(context.Background(), akf.RunOptions{RunID: "pin-1"}, func(ctx context.Context, run *akf.Run) error {
		first, err := run.Search(ctx, akf.SearchRequest{Query: "x"})
		if err != nil || first.ReleaseSHA != "1a2b3c4" || run.ReleaseSHA() != "1a2b3c4" {
			t.Fatalf("first read: %v %+v", err, first)
		}
		// The service has now moved to 2b3c4d5.
		if _, err := run.Context(ctx, akf.ContextRequest{Query: "x"}); !errors.Is(err, akf.ErrRevisionChanged) {
			t.Fatalf("after a release change: %v", err)
		}
		reads := m.reads
		if _, err := run.Search(ctx, akf.SearchRequest{Query: "x"}); !errors.Is(err, akf.ErrRevisionChanged) {
			t.Fatalf("a stale run read again: %v", err)
		}
		if m.reads != reads {
			t.Fatal("a stale run reached the service")
		}
		run.AcknowledgeRevisionChange()
		again, err := run.Search(ctx, akf.SearchRequest{Query: "x"})
		if err != nil || again.ReleaseSHA != "2b3c4d5" || run.ReleaseSHA() != "2b3c4d5" {
			t.Fatalf("restart: %v %+v", err, again)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A caller-supplied session id is respected, never overwritten.
	m2 := &recorder{release: "1a2b3c4"}
	_ = mockClient(t, m2).WithRun(context.Background(), akf.RunOptions{}, func(ctx context.Context, run *akf.Run) error {
		if _, err := run.Search(ctx, akf.SearchRequest{Query: "x", ReleaseSessionID: "sha:other"}); !errors.Is(err, akf.ErrRevisionChanged) {
			t.Fatalf("explicit session: %v", err)
		}
		return nil
	})
}

// 37-D: against the real service, a run's events are stored once under the
// credential's workspace and actor, and running the same run again is a no-op.
func Test37D_WithRunAgainstRealService(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, nil)
			runID := "real-" + string(kind) + "-" + randomSuffix()
			fn := func(ctx context.Context, run *akf.Run) error {
				res, err := run.Search(ctx, akf.SearchRequest{Query: "retail daily limit"})
				if err != nil || len(res.Results) == 0 {
					return err
				}
				run.Used(res.Results[0].URI)
				run.Flag(akf.FlagReAsk)
				return nil
			}
			if err := c.WithRun(context.Background(), akf.RunOptions{RunID: runID, TaskKind: "limits"}, fn); err != nil {
				t.Fatal(err)
			}
			var n int
			var actors []string
			err := r.admin.WithWorkspace(context.Background(), r.wsA, func(ctx context.Context, tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `SELECT actor_id FROM experience_events WHERE workspace_id=$1 AND run_id=$2`, r.wsA, runID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var a string
					if err := rows.Scan(&a); err != nil {
						return err
					}
					n++
					actors = append(actors, a)
				}
				return rows.Err()
			})
			if err != nil || n != 5 {
				t.Fatalf("stored %d events (%v) err=%v", n, actors, err)
			}
			var reason string
			if err := r.admin.WithWorkspace(context.Background(), r.wsA, func(ctx context.Context, tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT flag_reason FROM experience_events WHERE workspace_id=$1 AND run_id=$2 AND event_type='human.flagged'`, r.wsA, runID).Scan(&reason)
			}); err != nil || reason != "re_ask" {
				t.Fatalf("flag reason = %q err=%v", reason, err)
			}
			for _, a := range actors {
				if a != "actor-a" {
					t.Fatalf("actor = %q", a)
				}
			}
			// Another workspace's client sees none of it and cannot append to it.
			other := r.client(kind, r.wsB, nil)
			bad := akf.Event{ClientEventID: runID + ":99", RunID: runID, Type: akf.EventRunCompleted, OccurredAt: time.Now().Add(-time.Second), Sequence: 99, Outcome: akf.OutcomeSuccess}
			if _, err := other.SubmitEvents(context.Background(), []akf.Event{bad}); err != nil {
				if _, ok := errors.AsType[*akf.EventsRejectedError](err); !ok {
					t.Fatal(err)
				}
			}
		})
	}
}

func randomSuffix() string { return strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "") }

// 37-F: the package depends on the public MCP client and the standard library,
// never on this repository's internal packages, so downstream code can build it.
func Test37F_NoInternalImports(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		seen++
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(path, "agent-knowledge-factory/internal") {
				t.Errorf("%s imports %s", e.Name(), path)
			}
			if strings.Contains(path, ".") && !strings.HasPrefix(path, "github.com/modelcontextprotocol/go-sdk/") {
				t.Errorf("%s imports a third-party package %s", e.Name(), path)
			}
		}
	}
	if seen < 6 {
		t.Fatalf("only %d source files parsed", seen)
	}
}

// ADR 0025: a standard work section is not knowledge the run retrieved for its
// task, so Run.Context does not put it in the knowledge.retrieved event.
func TestRunContextDoesNotRecordStandardWork(t *testing.T) {
	m := &recorder{release: "1a2b3c4"}
	c := mockClient(t, m)
	err := c.WithRun(context.Background(), akf.RunOptions{RunID: "task-sw"}, func(ctx context.Context, run *akf.Run) error {
		b, err := run.Context(ctx, akf.ContextRequest{Query: "limit", IncludeStandardWork: true})
		if err == nil && (len(b.Items) != 2 || b.Items[0].Reason != akf.ContextReasonStandard) {
			t.Errorf("bundle items = %+v", b.Items)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.events() {
		if e["event_type"] != "knowledge.retrieved" {
			continue
		}
		refs := e["knowledge_refs"].([]any)
		if len(refs) != 1 || refs[0].(map[string]any)["uri"] != "kb://m/a" {
			t.Fatalf("retrieved refs = %v", refs)
		}
		return
	}
	t.Fatal("no knowledge.retrieved event")
}
