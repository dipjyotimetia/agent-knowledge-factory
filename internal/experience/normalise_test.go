package experience_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "examples", "banking", "experience", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// nativeFixture decodes the banking native batch into validated events.
func nativeFixture(t *testing.T) []experience.Event {
	t.Helper()
	batch, err := experience.DecodeBatch(fixture(t, "native-batch.json"), experience.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	var out []experience.Event
	for _, rawEvent := range batch.Events {
		d, rej := experience.DecodeEvent(rawEvent, fixedNow, experience.DefaultLimits())
		if rej != nil {
			t.Fatal(rej)
		}
		out = append(out, d.Event)
	}
	return out
}

func otelEvents(t *testing.T, doc []byte) ([]experience.Event, experience.OTelReport) {
	t.Helper()
	envelopes, report, err := experience.FromOTelJSON(doc)
	if err != nil {
		t.Fatal(err)
	}
	var out []experience.Event
	for _, env := range envelopes {
		rawEvent, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		d, rej := experience.DecodeEvent(rawEvent, fixedNow, experience.DefaultLimits())
		if rej != nil {
			t.Fatalf("adapter emitted an event the decoder rejects: %v", rej)
		}
		out = append(out, d.Event)
	}
	return out, report
}

func stored(events []experience.Event, received time.Time) []experience.StoredEvent {
	out := make([]experience.StoredEvent, len(events))
	for i, ev := range events {
		out[i] = experience.StoredEvent{Event: ev, ID: fmt.Sprintf("id-%d", i), ActorID: "banking-qe", ReceivedAt: received,
			ExpiresAt: received.Add(30 * 24 * time.Hour)}
	}
	return out
}

// Test26ANativeAndOTelEquivalent: the native batch and the equivalent OTLP
// export produce the same semantic events and the same ordered summary. The
// run has no reported outcome, so it stays unknown and is not success.
func Test26ANativeAndOTelEquivalent(t *testing.T) {
	native := nativeFixture(t)
	otel, report := otelEvents(t, fixture(t, "otel-run.json"))
	if len(native) != 5 || len(otel) != len(native) {
		t.Fatalf("native=%d otel=%d", len(native), len(otel))
	}
	for i := range native {
		a, b := native[i], otel[i]
		a.ClientEventID, b.ClientEventID = "", ""
		if !reflect.DeepEqual(a, b) {
			t.Errorf("event %d differs:\nnative %+v\notel   %+v", i, a, b)
		}
	}
	if report.Spans != 5 || report.MappedSpans != 4 || report.UnsupportedSpans != 1 || report.UnsupportedAttribute != 2 {
		t.Errorf("report = %+v", report)
	}
	at := fixedNow
	sn := experience.Reduce("ws", "banking-qe", "run-qe-1", stored(native, at), at)
	so := experience.Reduce("ws", "banking-qe", "run-qe-1", stored(otel, at), at)
	if !reflect.DeepEqual(sn, so) {
		t.Fatalf("summaries differ:\n%+v\n%+v", sn, so)
	}
	if sn.Outcome != experience.OutcomeUnknown || sn.OutcomeSource != experience.SourceNone || !sn.Complete || sn.Status != "completed" {
		t.Errorf("outcome inferred without a report: %+v", sn)
	}
	if sn.ActiveRevision != sha40 || sn.AgentVersion != "qe-agent-1.4.0" || sn.ToolCalls != 1 || sn.KnowledgeRetrieved != 1 ||
		sn.KnowledgeUsed != 1 || !reflect.DeepEqual(sn.KnowledgeRevisions, []string{sha40}) || sn.InputTokens != 1800 {
		t.Errorf("summary = %+v", sn)
	}
	if sn.DurationMS == nil || *sn.DurationMS != 4000 {
		t.Errorf("duration = %v", sn.DurationMS)
	}
}

// Test26ANoContentCopied: prompt, completion and tool arguments are never read
// by the adapter. They are only counted.
func Test26ANoContentCopied(t *testing.T) {
	envelopes, _, err := experience.FromOTelJSON(fixture(t, "otel-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(envelopes)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"synthetic prompt", "never read", "synthetic"} {
		if strings.Contains(string(out), leaked) {
			t.Fatalf("adapter copied content %q", leaked)
		}
	}
}

// Test26AOTelOrderIndependent: span order in the export does not change the
// output, so Go map iteration or file order never decides the conversation.
func Test26AOTelOrderIndependent(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(fixture(t, "otel-run.json"), &doc); err != nil {
		t.Fatal(err)
	}
	spans := doc["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	want, _, err := experience.FromOTelJSON(fixture(t, "otel-run.json"))
	if err != nil {
		t.Fatal(err)
	}
	for shift := 1; shift < len(spans); shift++ {
		rotated := append(append([]any{}, spans[shift:]...), spans[:shift]...)
		doc["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"] = rotated
		body, _ := json.Marshal(doc)
		got, _, err := experience.FromOTelJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("rotation %d changed the output", shift)
		}
	}
}

func otelDoc(runAttrs string, status string, extra string) []byte {
	return []byte(fmt.Sprintf(`{"resourceSpans":[{"resource":{"attributes":[{"key":"akf.run.id","value":{"stringValue":"run-x"}}]},
	"scopeSpans":[{"spans":[{"traceId":"0af7651916cd43dd8448eb211c80319c","spanId":"b7ad6b7169203331","name":"agent",
	"startTimeUnixNano":"1793613600000000000","endTimeUnixNano":"1793613601000000000","status":{"code":%s},
	"attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"invoke_agent"}}%s]}%s]}]}]}`, status, runAttrs, extra))
}

func Test26AOTelOutcomeMapping(t *testing.T) {
	str := func(k, v string) string { return fmt.Sprintf(`,{"key":%q,"value":{"stringValue":%q}}`, k, v) }
	cases := []struct {
		name   string
		attrs  string
		status string
		want   experience.Outcome
		source experience.OutcomeSource
	}{
		{"unset stays unknown", "", "0", experience.OutcomeUnknown, experience.SourceNone},
		{"missing status stays unknown", "", `{}`, experience.OutcomeUnknown, experience.SourceNone},
		{"error is failure", "", "2", experience.OutcomeFailure, experience.SourceAgentReported},
		{"string enum error", "", `"STATUS_CODE_ERROR"`, experience.OutcomeFailure, experience.SourceAgentReported},
		{"explicit ok is success", "", "1", experience.OutcomeSuccess, experience.SourceAgentReported},
		{"explicit outcome wins", str("akf.outcome", "cancelled"), "2", experience.OutcomeCancelled, experience.SourceAgentReported},
		{"invalid explicit outcome ignored", str("akf.outcome", "great"), "0", experience.OutcomeUnknown, experience.SourceNone},
		{"independent check wins", str("akf.check.ref", "ci-77") + str("akf.check.outcome", "failure"), "1", experience.OutcomeFailure, experience.SourceIndependentCheck},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			if !strings.HasPrefix(status, "{") {
				status = tc.status
			} else {
				status = "null"
			}
			events, _ := otelEvents(t, otelDoc(tc.attrs, status, ""))
			s := experience.Reduce("ws", "a", "run-x", stored(events, fixedNow), fixedNow)
			if s.Outcome != tc.want || s.OutcomeSource != tc.source {
				t.Fatalf("outcome=%s source=%s, want %s %s", s.Outcome, s.OutcomeSource, tc.want, tc.source)
			}
		})
	}
}

func Test26AOTelRejectsMalformed(t *testing.T) {
	good := string(fixture(t, "otel-run.json"))
	for name, doc := range map[string]string{
		"not json":      `{`,
		"no spans":      `{"resourceSpans":[]}`,
		"empty object":  `{}`,
		"duplicate key": `{"resourceSpans":[],"resourceSpans":[]}`,
		"bad utf8":      "{\"resourceSpans\":\"\xff\"}",
		"trailing":      good + "{}",
	} {
		if _, _, err := experience.FromOTelJSON([]byte(doc)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// A span with an invalid ID is unsupported and counted, not guessed.
	bad := strings.Replace(good, `"spanId": "b7ad6b7169203331"`, `"spanId": "short"`, 1)
	envelopes, report, err := experience.FromOTelJSON([]byte(bad))
	if err != nil || report.UnsupportedSpans != 2 || len(envelopes) != 3 {
		t.Fatalf("err=%v report=%+v events=%d", err, report, len(envelopes))
	}
}

// Test26ATranscriptAdapterKeepsNoText: the legacy trace document is reduced to
// a turn count. No completion is invented.
func Test26ATranscriptAdapterKeepsNoText(t *testing.T) {
	doc, err := traces.ImportJSON([]byte(`{"turns":[{"role":"user","text":"private question about account 12345"},{"role":"assistant","text":"answer"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	envelopes := experience.FromTranscript("run-legacy", doc, fixedNow)
	out, _ := json.Marshal(envelopes)
	if strings.Contains(string(out), "private") || strings.Contains(string(out), "answer") {
		t.Fatalf("transcript text copied: %s", out)
	}
	rawEvent, _ := json.Marshal(envelopes[0])
	d, rej := experience.DecodeEvent(rawEvent, fixedNow, experience.DefaultLimits())
	if rej != nil || len(envelopes) != 1 || *d.Event.Attributes.TurnCount != 2 {
		t.Fatalf("rej=%v events=%d", rej, len(envelopes))
	}
	s := experience.Reduce("ws", "a", "run-legacy", stored([]experience.Event{d.Event}, fixedNow), fixedNow)
	if s.Status != "in_progress" || s.Outcome != experience.OutcomeUnknown || s.Complete {
		t.Fatalf("summary invented a result: %+v", s)
	}
}

func permutations(n int) [][]int {
	if n == 1 {
		return [][]int{{0}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for i := 0; i <= len(p); i++ {
			q := append(append(append([]int{}, p[:i]...), n-1), p[i:]...)
			out = append(out, q)
		}
	}
	return out
}

// Test26BReducerIsOrderIndependent: every delivery order of the fixture run
// reduces to the identical summary.
func Test26BReducerIsOrderIndependent(t *testing.T) {
	events := nativeFixture(t)
	want := experience.Reduce("ws", "a", "run-qe-1", stored(events, fixedNow), fixedNow)
	for _, perm := range permutations(len(events)) {
		shuffled := make([]experience.Event, len(events))
		for i, j := range perm {
			shuffled[i] = events[j]
		}
		got := experience.Reduce("ws", "a", "run-qe-1", stored(shuffled, fixedNow), fixedNow)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("permutation %v changed the summary", perm)
		}
	}
}

func event(t *testing.T, over map[string]any) experience.Event {
	t.Helper()
	d, rej := decode(t, base(over), experience.DefaultLimits())
	if rej != nil {
		t.Fatal(rej)
	}
	return d.Event
}

// Test26BCompletionConflictNeverSilentlyOverwrites: a second, disagreeing
// completion is flagged and the earlier terminal outcome stays, in any delivery
// order.
func Test26BCompletionConflictNeverSilentlyOverwrites(t *testing.T) {
	first := event(t, map[string]any{"client_event_id": "c1", "sequence": 5, "outcome": "success"})
	second := event(t, map[string]any{"client_event_id": "c2", "sequence": 6, "outcome": "failure"})
	start := event(t, map[string]any{"client_event_id": "s", "event_type": "run.started", "sequence": 0})
	for _, order := range [][]experience.Event{{start, first, second}, {second, first, start}, {first, start, second}} {
		s := experience.Reduce("ws", "a", "run-1", stored(order, fixedNow), fixedNow)
		if s.Outcome != experience.OutcomeSuccess || !s.CompletionConflict {
			t.Fatalf("outcome=%s conflict=%t", s.Outcome, s.CompletionConflict)
		}
	}
	same := event(t, map[string]any{"client_event_id": "c3", "sequence": 7, "outcome": "success"})
	s := experience.Reduce("ws", "a", "run-1", stored([]experience.Event{start, first, same}, fixedNow), fixedNow)
	if s.CompletionConflict {
		t.Fatal("agreeing duplicate completion flagged as conflict")
	}
}

func Test26BSequenceConflictAndIncompleteRuns(t *testing.T) {
	a := event(t, map[string]any{"client_event_id": "a", "event_type": "run.started", "sequence": 1})
	b := event(t, map[string]any{"client_event_id": "b", "sequence": 1})
	s := experience.Reduce("ws", "a", "run-1", stored([]experience.Event{a, b}, fixedNow), fixedNow)
	if s.SequenceConflicts != 1 || !s.Complete {
		t.Fatalf("summary = %+v", s)
	}
	// Completion arrives before the start: incomplete, not failed or successful.
	only := experience.Reduce("ws", "a", "run-1", stored([]experience.Event{b}, fixedNow), fixedNow)
	if only.Complete || !reflect.DeepEqual(only.Missing, []string{"run.started"}) || only.Outcome != experience.OutcomeUnknown {
		t.Fatalf("summary = %+v", only)
	}
	started := experience.Reduce("ws", "a", "run-1", stored([]experience.Event{a}, fixedNow), fixedNow)
	if started.Status != "in_progress" || started.Outcome != experience.OutcomeUnknown || started.OutcomeSource != experience.SourceNone ||
		!reflect.DeepEqual(started.Missing, []string{"run.completed"}) || started.AgentVersion != experience.Unknown || started.Model != experience.Unknown {
		t.Fatalf("summary = %+v", started)
	}
	empty := experience.Reduce("ws", "a", "run-1", nil, fixedNow)
	if empty.Outcome != experience.OutcomeUnknown || empty.Complete {
		t.Fatalf("summary = %+v", empty)
	}
}

func Test26FToolFailuresAndCorrectionsCounted(t *testing.T) {
	events := []experience.Event{
		event(t, map[string]any{"client_event_id": "t1", "event_type": "tool.completed", "tool_name": "q", "outcome": "failure", "sequence": 1, "error_code": "timeout"}),
		event(t, map[string]any{"client_event_id": "t2", "event_type": "tool.completed", "tool_name": "q", "outcome": "success", "sequence": 2}),
		event(t, map[string]any{"client_event_id": "h1", "event_type": "human.corrected", "sequence": 3}),
	}
	s := experience.Reduce("ws", "a", "run-1", stored(events, fixedNow), fixedNow)
	if s.ToolCalls != 2 || s.ToolFailures != 1 || s.Corrections != 1 {
		t.Fatalf("summary = %+v", s)
	}
}
