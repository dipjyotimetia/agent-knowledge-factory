package experience_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
)

var fixedNow = time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

const (
	sha40    = "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"
	traceHex = "0af7651916cd43dd8448eb211c80319c"
	// Synthetic sentinels. They are not real credentials.
	awsSentinel = "AKIAABCDEFGHIJKLMNOP"
	ghSentinel  = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
)

// base returns a valid run.completed event map with overrides applied. A nil
// override value deletes the key.
func base(over map[string]any) map[string]any {
	m := map[string]any{
		"schema_version": 1, "client_event_id": "evt-1", "run_id": "run-1", "event_type": "run.completed",
		"occurred_at": "2026-11-02T11:59:00Z", "sequence": 3,
	}
	for k, v := range over {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

func raw(t *testing.T, m map[string]any) []byte {
	t.Helper()
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func decode(t *testing.T, m map[string]any, lim experience.Limits) (experience.Decoded, *experience.RejectError) {
	t.Helper()
	return experience.DecodeEvent(raw(t, m), fixedNow, lim)
}

// Test26DEventValidation covers acceptance 26-D: unknown schemas, oversize and
// malformed fields, timestamps and secrets are rejected before storage, and the
// reason is a stable code that never echoes input.
func Test26DEventValidation(t *testing.T) {
	refs := func(n int) []map[string]string {
		out := make([]map[string]string, n)
		for i := range out {
			out[i] = map[string]string{"uri": "kb://banking/doc-" + string(rune('a'+i%26)) + strings.Repeat("x", i), "release_sha": sha40}
		}
		return out
	}
	cases := []struct {
		name   string
		over   map[string]any
		reason string
	}{
		{"valid", nil, ""},
		{"unknown top-level field", map[string]any{"prompt": "hello"}, experience.ReasonUnknownField},
		{"unknown schema version", map[string]any{"schema_version": 2}, experience.ReasonUnsupportedVersion},
		{"missing schema version", map[string]any{"schema_version": nil}, experience.ReasonMissingField},
		{"non-integer schema version", map[string]any{"schema_version": "1"}, experience.ReasonInvalidField},
		{"missing run", map[string]any{"run_id": nil}, experience.ReasonMissingField},
		{"missing sequence", map[string]any{"sequence": nil}, experience.ReasonMissingField},
		{"negative sequence", map[string]any{"sequence": -1}, experience.ReasonInvalidField},
		{"unknown event type", map[string]any{"event_type": "run.exploded"}, experience.ReasonInvalidField},
		{"run id with space", map[string]any{"run_id": "run 1"}, experience.ReasonInvalidField},
		{"run id too long", map[string]any{"run_id": strings.Repeat("r", 129)}, experience.ReasonInvalidField},
		{"offset timestamp", map[string]any{"occurred_at": "2026-11-02T11:59:00+02:00"}, experience.ReasonInvalidField},
		{"date only", map[string]any{"occurred_at": "2026-11-02"}, experience.ReasonInvalidField},
		{"within skew", map[string]any{"occurred_at": "2026-11-02T12:04:00Z"}, ""},
		{"beyond skew", map[string]any{"occurred_at": "2026-11-02T12:06:00Z"}, experience.ReasonTimestampFuture},
		{"bad trace id", map[string]any{"trace_id": "xyz"}, experience.ReasonInvalidField},
		{"zero trace id", map[string]any{"trace_id": strings.Repeat("0", 32)}, experience.ReasonInvalidField},
		{"upper-case trace id", map[string]any{"trace_id": strings.ToUpper(traceHex)}, experience.ReasonInvalidField},
		{"parent without span", map[string]any{"parent_span_id": "0123456789abcdef"}, experience.ReasonInvalidField},
		{"negative duration", map[string]any{"duration_ms": -5}, experience.ReasonInvalidField},
		{"fractional duration", map[string]any{"duration_ms": 1.5}, experience.ReasonInvalidField},
		{"huge duration", map[string]any{"duration_ms": int64(2_000_000_000_000)}, experience.ReasonInvalidField},
		{"string tokens", map[string]any{"input_tokens": "12"}, experience.ReasonInvalidField},
		{"bad outcome", map[string]any{"outcome": "great"}, experience.ReasonInvalidField},
		{"error code with slash", map[string]any{"error_code": "a/b"}, experience.ReasonInvalidField},
		{"unknown attribute", map[string]any{"attributes": map[string]any{"transcript": "hi"}}, experience.ReasonUnknownField},
		{"nested attribute object", map[string]any{"attributes": map[string]any{"model": map[string]any{"a": 1}}}, experience.ReasonInvalidField},
		{"version attribute on wrong type", map[string]any{"attributes": map[string]any{"model": "m"}}, experience.ReasonInvalidField},
		{"check ref without outcome", map[string]any{"attributes": map[string]any{"check_ref": "ci-1"}}, experience.ReasonInvalidField},
		{"check pair on run.completed", map[string]any{"attributes": map[string]any{"check_ref": "ci-1", "check_outcome": "success"}}, ""},
		{"refs on run.completed", map[string]any{"knowledge_refs": refs(1)}, experience.ReasonInvalidField},
		{"retrieved without refs", map[string]any{"event_type": "knowledge.retrieved"}, experience.ReasonInvalidField},
		{"retrieved with refs", map[string]any{"event_type": "knowledge.retrieved", "knowledge_refs": refs(1)}, ""},
		{"21 refs", map[string]any{"event_type": "knowledge.used", "knowledge_refs": refs(21)}, experience.ReasonInvalidField},
		{"20 refs", map[string]any{"event_type": "knowledge.used", "knowledge_refs": refs(20)}, ""},
		{"http ref", map[string]any{"event_type": "knowledge.used", "knowledge_refs": []map[string]string{{"uri": "https://evil.example/x", "release_sha": sha40}}}, experience.ReasonInvalidField},
		{"file ref", map[string]any{"event_type": "knowledge.used", "knowledge_refs": []map[string]string{{"uri": "file:///etc/passwd", "release_sha": sha40}}}, experience.ReasonInvalidField},
		{"ref without sha", map[string]any{"event_type": "knowledge.used", "knowledge_refs": []map[string]string{{"uri": "kb://banking/a", "release_sha": "latest"}}}, experience.ReasonInvalidField},
		{"ref unknown sha", map[string]any{"event_type": "knowledge.used", "knowledge_refs": []map[string]string{{"uri": "kb://banking/a", "release_sha": "unknown"}}}, ""},
		{"tool without name", map[string]any{"event_type": "tool.completed"}, experience.ReasonInvalidField},
		{"tool with name", map[string]any{"event_type": "tool.completed", "tool_name": "query-movements", "outcome": "failure", "error_code": "timeout"}, ""},
		{"tool name on run", map[string]any{"tool_name": "query-movements"}, experience.ReasonInvalidField},
		{"outcome on run.started", map[string]any{"event_type": "run.started", "outcome": "success"}, experience.ReasonInvalidField},
		{"correction text on run", map[string]any{"correction_text": "no"}, experience.ReasonInvalidField},
		{"aws key as run id", map[string]any{"run_id": awsSentinel}, experience.ReasonSecretDetected},
		{"token as task kind", map[string]any{"task_kind": ghSentinel}, experience.ReasonSecretDetected},
		{"secret in attribute", map[string]any{"event_type": "run.started", "attributes": map[string]any{"model": awsSentinel}}, experience.ReasonSecretDetected},
		{"secret in ref", map[string]any{"event_type": "knowledge.used", "knowledge_refs": []map[string]string{{"uri": "kb://x/" + awsSentinel, "release_sha": sha40}}}, experience.ReasonSecretDetected},
		{"secret in correction", map[string]any{"event_type": "human.corrected", "correction_text": "use password=hunter2hunter2 now"}, experience.ReasonSecretDetected},
		{"bearer in correction", map[string]any{"event_type": "human.corrected", "correction_text": "Authorization: Bearer abcdefghijklmnop"}, experience.ReasonSecretDetected},
		{"correction too long", map[string]any{"event_type": "human.corrected", "correction_text": strings.Repeat("a", 2049)}, experience.ReasonTextTooLong},
		{"correction at limit", map[string]any{"event_type": "human.corrected", "correction_text": strings.Repeat("a", 2048)}, ""},
		{"control character in correction", map[string]any{"event_type": "human.corrected", "correction_text": "bad\u0000text"}, experience.ReasonInvalidField},
	}
	lim := experience.DefaultLimits()
	lim.AllowCorrectionText = true
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, rej := decode(t, base(tc.over), lim)
			got := ""
			if rej != nil {
				got = rej.Code
				if strings.Contains(rej.Error(), awsSentinel) || strings.Contains(rej.Error(), ghSentinel) || strings.Contains(rej.Error(), "hunter2") {
					t.Fatalf("rejection echoes input: %v", rej)
				}
			}
			if got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

func Test26DMalformedJSON(t *testing.T) {
	good := string(raw(t, base(nil)))
	cases := map[string]string{
		"truncated":        good[:len(good)-2],
		"trailing garbage": good + `{"x":1}`,
		"duplicate key":    `{"schema_version":1,"schema_version":1,"client_event_id":"e","run_id":"r","event_type":"run.started","occurred_at":"2026-11-02T11:00:00Z","sequence":0}`,
		"duplicate nested": `{"schema_version":1,"client_event_id":"e","run_id":"r","event_type":"run.started","occurred_at":"2026-11-02T11:00:00Z","sequence":0,"attributes":{"model":"a","model":"b"}}`,
		"array":            `[1,2]`,
		"overflow number":  strings.Replace(good, `"sequence":3`, `"sequence":1e999`, 1),
		"invalid utf8":     "{\"schema_version\":1,\"run_id\":\"\xff\"}",
		"too deep":         `{"schema_version":1,"attributes":{"a":{"b":{"c":{"d":{"e":{"f":{"g":1}}}}}}}}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, rej := experience.DecodeEvent([]byte(input), fixedNow, experience.DefaultLimits()); rej == nil {
				t.Fatal("malformed event accepted")
			}
		})
	}
}

func Test26DBatchEnvelope(t *testing.T) {
	lim := experience.DefaultLimits()
	event := string(raw(t, base(nil)))
	mk := func(n int) string {
		return `{"schema_version":1,"events":[` + strings.TrimSuffix(strings.Repeat(event+",", n), ",") + `]}`
	}
	if _, err := experience.DecodeBatch([]byte(mk(100)), lim); err != nil {
		t.Fatalf("100 events: %v", err)
	}
	if _, err := experience.DecodeBatch([]byte(mk(101)), lim); !errors.Is(err, experience.ErrTooMany) {
		t.Fatalf("101 events: %v", err)
	}
	small := lim
	small.MaxBatchBytes = 100
	if _, err := experience.DecodeBatch([]byte(mk(1)), small); !errors.Is(err, experience.ErrTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
	for name, body := range map[string]string{
		"empty events":    `{"schema_version":1,"events":[]}`,
		"no events":       `{"schema_version":1}`,
		"wrong version":   `{"schema_version":2,"events":[` + event + `]}`,
		"unknown field":   `{"schema_version":1,"events":[` + event + `],"extra":1}`,
		"duplicate key":   `{"schema_version":1,"events":[` + event + `],"events":[]}`,
		"not an object":   `[` + event + `]`,
		"events not list": `{"schema_version":1,"events":"x"}`,
	} {
		if _, err := experience.DecodeBatch([]byte(body), lim); !errors.Is(err, experience.ErrBatchInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Test26DCorrectionTextSanitised: customer identifiers are replaced and text is
// dropped, not stored, unless the deployment opts in. The idempotency digest is
// identical either way so a config change cannot turn a retry into a conflict.
func Test26DCorrectionTextSanitised(t *testing.T) {
	text := "Wrong key. Contact jane.doe@example.test or 555-123-4567, card 4111 1111 1111 1111, IBAN GB82 WEST 1234 5698 7654 32."
	m := base(map[string]any{"event_type": "human.corrected", "correction_text": text})
	allowed := experience.DefaultLimits()
	allowed.AllowCorrectionText = true
	on, rej := decode(t, m, allowed)
	if rej != nil {
		t.Fatal(rej)
	}
	for _, leaked := range []string{"jane.doe", "555-123-4567", "4111", "GB82", "WEST 1234"} {
		if strings.Contains(on.Event.CorrectionText, leaked) {
			t.Errorf("customer identifier %q survived: %q", leaked, on.Event.CorrectionText)
		}
	}
	if !strings.Contains(on.Event.CorrectionText, "Wrong key.") {
		t.Errorf("text was destroyed: %q", on.Event.CorrectionText)
	}
	off, rej := decode(t, m, experience.DefaultLimits())
	if rej != nil {
		t.Fatal(rej)
	}
	if off.Event.CorrectionText != "" || !off.Event.TextDropped {
		t.Fatalf("text stored without opt-in: %+v", off.Event)
	}
	if off.Digest != on.Digest {
		t.Fatal("digest depends on the opt-in setting")
	}
}

func Test26BDigestIgnoresKeyOrderAndServerFields(t *testing.T) {
	a := `{"schema_version":1,"client_event_id":"e","run_id":"r","event_type":"run.started","occurred_at":"2026-11-02T11:00:00Z","sequence":0,"attributes":{"model":"m","agent_version":"1"}}`
	b := `{"sequence":0,"attributes":{"agent_version":"1","model":"m"},"occurred_at":"2026-11-02T11:00:00.000Z","event_type":"run.started","run_id":"r","client_event_id":"e","schema_version":1}`
	da, ra := experience.DecodeEvent([]byte(a), fixedNow, experience.DefaultLimits())
	db, rb := experience.DecodeEvent([]byte(b), fixedNow, experience.DefaultLimits())
	if ra != nil || rb != nil {
		t.Fatal(ra, rb)
	}
	if da.Digest != db.Digest {
		t.Fatal("digest differs for the same semantic event")
	}
	c := strings.Replace(a, `"model":"m"`, `"model":"n"`, 1)
	dc, _ := experience.DecodeEvent([]byte(c), fixedNow, experience.DefaultLimits())
	if dc.Digest == da.Digest {
		t.Fatal("different content has the same digest")
	}
}
