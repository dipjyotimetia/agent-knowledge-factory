package experience_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/jackc/pgx/v5"
)

// TestFlagValidation: a human.flagged event needs an enumerated reason and
// carries nothing else; no other event type can carry a reason (ADR 0025).
func TestFlagValidation(t *testing.T) {
	flag := func(over map[string]any) map[string]any {
		m := map[string]any{"event_type": "human.flagged", "flag_reason": "re_ask"}
		for k, v := range over {
			m[k] = v
		}
		return base(m)
	}
	lim := experience.DefaultLimits()
	lim.AllowCorrectionText = true
	cases := []struct {
		name string
		ev   map[string]any
		code string
	}{
		{"every reason", nil, ""},
		{"missing reason", flag(map[string]any{"flag_reason": nil}), experience.ReasonMissingField},
		{"unknown reason", flag(map[string]any{"flag_reason": "angry"}), experience.ReasonInvalidField},
		{"reason on correction", base(map[string]any{"event_type": "human.corrected", "flag_reason": "frustration"}), experience.ReasonInvalidField},
		{"reason on completion", base(map[string]any{"flag_reason": "frustration"}), experience.ReasonInvalidField},
		{"text on flag", flag(map[string]any{"correction_text": "the person was upset"}), experience.ReasonInvalidField},
		{"refs on flag", flag(map[string]any{"knowledge_refs": []map[string]string{{"uri": "kb://banking/a", "release_sha": sha40}}}), experience.ReasonInvalidField},
		{"outcome on flag", flag(map[string]any{"outcome": "failure"}), experience.ReasonInvalidField},
	}
	for _, tc := range cases {
		if tc.ev == nil {
			for _, r := range experience.FlagReasons {
				d, rej := decode(t, flag(map[string]any{"flag_reason": string(r)}), lim)
				if rej != nil || d.Event.FlagReason != r || d.Event.Type != experience.TypeHumanFlagged {
					t.Fatalf("reason %s: %+v %v", r, d.Event, rej)
				}
			}
			continue
		}
		_, rej := decode(t, tc.ev, lim)
		if rej == nil || rej.Code != tc.code {
			t.Errorf("%s: rejection = %v, want %s", tc.name, rej, tc.code)
		}
		if rej != nil && strings.Contains(rej.Error(), "upset") {
			t.Errorf("%s: rejection echoes input", tc.name)
		}
	}
}

// TestFlagReasonInDigestOnlyForFlags: the reason is part of a flag's digest,
// and the digest of every other event type is what it was before flags.
func TestFlagReasonInDigestOnlyForFlags(t *testing.T) {
	a, ra := decode(t, base(map[string]any{"event_type": "human.flagged", "flag_reason": "re_ask"}), experience.DefaultLimits())
	b, rb := decode(t, base(map[string]any{"event_type": "human.flagged", "flag_reason": "frustration"}), experience.DefaultLimits())
	if ra != nil || rb != nil || a.Digest == b.Digest {
		t.Fatalf("flag digests %s %s %v %v", a.Digest, b.Digest, ra, rb)
	}
	// A pinned digest of a pre-flag event: if this changes, every stored
	// event's idempotency key changed and retries across the upgrade conflict.
	d, rej := decode(t, base(nil), experience.DefaultLimits())
	if rej != nil {
		t.Fatal(rej)
	}
	const want = "befa6c1bd24058e4edf1c1284a3c01e21606e069729d0abcb7e68f1bfebb926e"
	if d.Digest != want {
		t.Fatalf("digest of a run.completed event changed: %s", d.Digest)
	}
}

// TestFlagStoredAndRead: a flag round-trips through the store with its reason
// and no text, and the database refuses a reason on any other type.
func TestFlagStoredAndRead(t *testing.T) {
	r := newRig(t, enabled())
	ev := map[string]any{"schema_version": 1, "client_event_id": "f1", "run_id": "run-f", "event_type": "human.flagged",
		"occurred_at": "2026-11-02T11:00:05Z", "sequence": 1, "flag_reason": "knowledge_wrong"}
	res := r.ingest(t, "qe", ev)
	if res.Receipts[0].Status != experience.StatusAccepted {
		t.Fatalf("receipt = %+v", res.Receipts[0])
	}
	if again := r.ingest(t, "qe", ev); again.Receipts[0].Status != experience.StatusDuplicate {
		t.Fatalf("retry = %+v", again.Receipts[0])
	}
	events, err := r.svc.Store.ListEvents(t.Context(), r.ws, experience.Cursor{}, 10, experience.EventFilter{})
	if err != nil || len(events) != 1 || events[0].FlagReason != experience.FlagKnowledgeWrong || events[0].CorrectionText != "" {
		t.Fatalf("events = %+v %v", events, err)
	}
	for _, update := range []string{
		`UPDATE experience_events SET flag_reason=NULL WHERE workspace_id=$1`,
		`UPDATE experience_events SET event_type='human.corrected' WHERE workspace_id=$1`,
		`UPDATE experience_events SET flag_reason='angry' WHERE workspace_id=$1`,
	} {
		err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, update, r.ws)
			return err
		})
		if err == nil {
			t.Fatalf("the database accepted %s", update)
		}
	}
}
