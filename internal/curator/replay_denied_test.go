package curator_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// lostDecision drops the first SaveDecision, as a worker crash after the last
// ledger row and before the decision would.
type lostDecision struct {
	*curator.MemoryLedger
	dropped bool
}

func (l *lostDecision) SaveDecision(ctx context.Context, ic curator.InvestigationContext, d curator.ProposalDecision) error {
	if !l.dropped {
		l.dropped = true
		return errors.New("worker lost before the decision was saved")
	}
	return l.MemoryLedger.SaveDecision(ctx, ic, d)
}

// A recorded terminal denial replays as the same stop. The replay never asks
// the provider again.
func TestReplayOfATerminalDenialMakesNoProviderCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  step
		reason string
	}{
		{"provider-refused", step{err: statusErr(401)}, curator.ReasonModelUnavailable},
		{"unsafe-output", reply("ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789"), curator.ReasonUnsafeOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			ledger := &lostDecision{MemoryLedger: r.ledger}
			r.cur.Ledger = ledger
			r.provider.steps = []step{tc.first}
			if _, err := r.run(); err == nil {
				t.Fatal("the dropped decision was not reported")
			}
			if r.provider.callCount() != 1 {
				t.Fatalf("first run calls = %d", r.provider.callCount())
			}
			replay := &scripted{name: "fake-model", steps: []step{reply(act("propose_patch", validDraft()))}}
			r.cur.Provider = replay
			dec, err := r.run()
			if err != nil {
				t.Fatal(err)
			}
			mustAbstain(t, dec, tc.reason)
			if replay.callCount() != 0 {
				t.Fatalf("the replay called the provider %d time(s) after a terminal denial", replay.callCount())
			}
		})
	}
}
