package learning_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
)

const flagSHA = "3f2a9c1d5b7e4a60918c2d4e6f8a0b1c3d5e7f90"

// flagRun builds a completed run of actor that cited uri (if any) and raised
// flags human.flagged events.
func flagRun(run, actor, uri string, flags int, infra bool) learning.Run {
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	var events []experience.StoredEvent
	seq := int64(0)
	add := func(typ experience.EventType, mut func(*experience.StoredEvent)) {
		ev := experience.StoredEvent{ID: fmt.Sprintf("%s-%d", run, seq), ActorID: actor,
			Event: experience.Event{RunID: run, Type: typ, Sequence: seq, OccurredAt: at.Add(time.Duration(seq) * time.Second)}}
		if mut != nil {
			mut(&ev)
		}
		events = append(events, ev)
		seq++
	}
	add(experience.TypeRunStarted, nil)
	if uri != "" {
		add(experience.TypeKnowledgeRetrieved, func(e *experience.StoredEvent) {
			e.Refs = []experience.KnowledgeRef{{URI: uri, ReleaseSHA: flagSHA}}
		})
	}
	if infra {
		add(experience.TypeToolCompleted, func(e *experience.StoredEvent) {
			e.ToolName, e.Outcome, e.ErrorCode = "q", experience.OutcomeFailure, "timeout"
		})
	}
	for range flags {
		add(experience.TypeHumanFlagged, func(e *experience.StoredEvent) { e.FlagReason = experience.FlagReAsk })
	}
	add(experience.TypeRunCompleted, func(e *experience.StoredEvent) { e.Outcome = experience.OutcomeSuccess })
	sum := experience.Summary{RunID: run, ActorID: actor, Status: "completed", Outcome: experience.OutcomeSuccess,
		TaskKind: "payments", ActiveRevision: flagSHA}
	return learning.NewRun(sum, events)
}

func flagSignals(runs ...learning.Run) []learning.Signal {
	var out []learning.Signal
	for _, r := range runs {
		out = append(out, learning.FlagDetector{}.Detect(r)...)
	}
	return out
}

func TestFlagDetector(t *testing.T) {
	if got := (learning.FlagDetector{}).Detect(flagRun("r0", "a", "kb://banking/a", 0, false)); got != nil {
		t.Fatalf("a run without a flag yields %+v", got)
	}
	sigs := learning.FlagDetector{}.Detect(flagRun("r1", "a", "kb://banking/a", 3, false))
	if len(sigs) != 1 {
		t.Fatalf("three flags in one run on one entity = %d signals, want 1", len(sigs))
	}
	s := sigs[0]
	if s.Kind != learning.KindHumanFlag || s.Reason != learning.ReasonHumanFlag || s.Entity != "kb://banking/a" ||
		!s.Counted || s.Release != flagSHA || !s.Reason.Knowledge() {
		t.Fatalf("signal = %+v", s)
	}
	none := learning.FlagDetector{}.Detect(flagRun("r2", "a", "", 1, false))
	if len(none) != 1 || none[0].Entity != learning.EntityNone {
		t.Fatalf("flag without cited knowledge = %+v", none)
	}
	infra := learning.FlagDetector{}.Detect(flagRun("r3", "a", "kb://banking/a", 1, true))
	if len(infra) != 1 || infra[0].Counted {
		t.Fatalf("flag in a run with an infrastructure failure = %+v, want uncounted", infra)
	}
	if !contains(reasonStrings(learning.RunReasons(flagRun("r4", "a", "", 1, false))), "human_flag") {
		t.Fatal("RunReasons lacks human_flag")
	}
}

func reasonStrings(in []learning.Reason) []string {
	out := make([]string, len(in))
	for i, r := range in {
		out[i] = string(r)
	}
	return out
}

// TestFlagSpamNeverEligible: one actor flagging in many runs never makes a
// human-flag candidate eligible, and many flags in one run count once. The
// policy is threshold 3 with an actor floor of 2 (ADR 0025).
func TestFlagSpamNeverEligible(t *testing.T) {
	spec := learning.DefaultKinds()[learning.KindHumanFlag]
	if !spec.CreatesGap || spec.Threshold != 3 || spec.MinActors != 2 {
		t.Fatalf("human-flag policy = %+v", spec)
	}
	minActors := max(1, spec.MinActors)
	var runs []learning.Run
	for i := range 20 {
		runs = append(runs, flagRun(fmt.Sprintf("spam-%d", i), "one-actor", "kb://banking/a", 5, false))
	}
	ev := learning.Evaluate(learning.SeverityMedium, flagSignals(runs...), spec.Threshold, minActors)
	if ev.Eligible || ev.DistinctRuns != 20 || ev.DistinctActors != 1 {
		t.Fatalf("single-actor spam = %+v", ev)
	}
	ev = learning.Evaluate(learning.SeverityMedium, flagSignals(
		flagRun("x1", "a", "kb://banking/a", 9, false), flagRun("x2", "b", "kb://banking/a", 1, false)), spec.Threshold, minActors)
	if ev.Eligible || ev.DistinctRuns != 2 {
		t.Fatalf("two runs = %+v", ev)
	}
	ev = learning.Evaluate(learning.SeverityMedium, flagSignals(
		flagRun("y1", "a", "kb://banking/a", 1, false), flagRun("y2", "b", "kb://banking/a", 1, false),
		flagRun("y3", "a", "kb://banking/a", 1, false)), spec.Threshold, minActors)
	if !ev.Eligible {
		t.Fatalf("three runs from two actors = %+v, want eligible", ev)
	}
}
