package discovery_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
)

// TestFlagActorFloor: human-flag needs two distinct actors even when the
// workspace accepts one, and follows a higher workspace setting (ADR 0025).
func TestFlagActorFloor(t *testing.T) {
	for _, tc := range []struct{ workspace, flag, correction int }{{0, 2, 1}, {1, 2, 1}, {3, 3, 3}} {
		st := discovery.SettingsFrom(config.Learning{MinDistinctActors: tc.workspace}, learning.DefaultKinds())
		if got := st.MinActorsFor(learning.KindHumanFlag); got != tc.flag {
			t.Errorf("min_distinct_actors=%d: human-flag needs %d actors, want %d", tc.workspace, got, tc.flag)
		}
		if got := st.MinActorsFor(learning.KindHumanCorrection); got != tc.correction {
			t.Errorf("min_distinct_actors=%d: human-correction needs %d actors, want %d", tc.workspace, got, tc.correction)
		}
		if got := st.Threshold(learning.KindHumanFlag); got != 3 {
			t.Errorf("human-flag threshold = %d, want 3", got)
		}
	}
	// No learning setting lowers the flag threshold.
	st := discovery.SettingsFrom(config.Learning{Threshold: 2, CorrectionThreshold: 2}, learning.DefaultKinds())
	if got := st.Threshold(learning.KindHumanFlag); got != 3 {
		t.Errorf("human-flag threshold with overrides = %d, want 3", got)
	}
}

// flagEnvelopes is one successful run that cited entityA and raised n flags.
func flagEnvelopes(run string, n int) []experience.Envelope {
	at := learningtest.Base.Add(time.Hour)
	seq := int64(0)
	env := func(typ experience.EventType, mut func(*experience.Envelope)) experience.Envelope {
		s := seq
		e := experience.Envelope{SchemaVersion: new(int64(1)), ClientEventID: fmt.Sprintf("%s-%d", run, s), RunID: run, EventType: typ,
			OccurredAt: at.Add(time.Duration(s) * time.Second).Format(time.RFC3339), Sequence: &s, TaskKind: "payments"}
		if mut != nil {
			mut(&e)
		}
		seq++
		return e
	}
	out := []experience.Envelope{
		env(experience.TypeRunStarted, nil),
		env(experience.TypeKnowledgeRetrieved, func(e *experience.Envelope) {
			e.KnowledgeRefs = []experience.KnowledgeRef{{URI: entityA, ReleaseSHA: "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"}}
		}),
	}
	for range n {
		out = append(out, env(experience.TypeHumanFlagged, func(e *experience.Envelope) { e.FlagReason = experience.FlagKnowledgeWrong }))
	}
	return append(out, env(experience.TypeRunCompleted, func(e *experience.Envelope) { e.Outcome = experience.OutcomeSuccess }))
}

// TestFlagsBecomeAGapOnlyThroughDiscovery: one actor flagging many runs
// stays observed; a second actor's flagged run makes the candidate eligible,
// and dispatch links it to a gap through the normal outbox.
func TestFlagsBecomeAGapOnlyThroughDiscovery(t *testing.T) {
	r := newRig(t)
	for i := range 4 {
		ingestEnvelopes(t, r, "agent-a", flagEnvelopes(fmt.Sprintf("flag-a-%d", i), 3))
	}
	r.drain(t)
	flags := r.list(t, discovery.ListFilter{Kind: learning.KindHumanFlag})
	if len(flags) != 1 || flags[0].Status != learning.StatusObserved || flags[0].DistinctRunCount != 4 || flags[0].DistinctActors != 1 {
		t.Fatalf("single-actor flags = %+v", flags)
	}
	if r.dispatch(t); r.gapCount(t) != 0 {
		t.Fatal("a single actor's flags became a gap")
	}
	ingestEnvelopes(t, r, "agent-b", flagEnvelopes("flag-b-0", 1))
	r.drain(t)
	flags = r.list(t, discovery.ListFilter{Kind: learning.KindHumanFlag})
	if len(flags) != 1 || flags[0].Status != learning.StatusEligible || flags[0].FindingKind != learning.FindingDomain || !flags[0].Support.Flagged {
		t.Fatalf("two-actor flags = %+v", flags)
	}
	r.dispatch(t)
	if r.gapCount(t) != 1 {
		t.Fatalf("gaps = %d, want 1", r.gapCount(t))
	}
}
