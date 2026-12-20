package replay

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
)

var promptDedupe = regexp.MustCompile("(?i)deduplicate by `([A-Za-z]+)`")

// reasonedPlan reads the retrieved text in the prompt as a model would and
// plans the dedupe call from it.
func reasonedPlan(prompt string) string {
	m := promptDedupe.FindStringSubmatch(prompt)
	if m == nil {
		return `{"calls":[],"final":{"status":"abstained"}}`
	}
	return `{"calls":[{"tool":"apply_events","args":{"dedupe_key":"` + m[1] + `"}}],"final":{"status":"done"}}`
}

func dedupeOnly(t *testing.T) Dataset {
	t.Helper()
	ds := shippedDataset(t)
	ds.Cases = nil
	for _, c := range shippedDataset(t).Cases {
		if c.CaseID == "exec-dedupe-key" {
			ds.Cases = append(ds.Cases, c)
		}
	}
	return ds
}

// 35-D: a model run is opt-in and labelled live. The provider's own token
// counts are reported, results are separated from deterministic ones by the
// mode, and the default is three paired repetitions.
func Test35DLiveModelRunIsLabelledAndRecordsItsConfiguration(t *testing.T) {
	ds := dedupeOnly(t)
	model := &scriptedModel{reply: reasonedPlan}
	runner := ModelRunner{Provider: model}
	req := request(ds, "eval-live")
	req.SeedPolicy = "per-trial"
	rep, err := Harness{Runner: runner}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != "live" || !rep.Runner.Live || rep.Runner.ModelID != "scripted-model-1" || rep.Repetitions != DefaultLiveRepetitions || rep.Request.SeedPolicy != "per-trial" {
		t.Fatalf("%+v %+v", rep.Mode, rep.Runner)
	}
	if rep.Paired.EligiblePairs != 3 || rep.Paired.Improved != 3 || model.calls != 6 {
		t.Fatalf("%+v calls=%d", rep.Paired, model.calls)
	}
	if a := rep.Arms[ArmCandidate]; a.InputTokens != 360 || a.OutputTokens != 90 || a.UsageSource != "provider" {
		t.Fatalf("usage: %+v", a)
	}
	if !strings.Contains(strings.Join(rep.Limitations, " "), "does not support a seed") || !strings.Contains(strings.Join(rep.Limitations, " "), "live model run") {
		t.Fatalf("limitations: %v", rep.Limitations)
	}
	if d := Decide(rep, GatePolicy{PassThreshold: 2.0 / 3.0}); d.Outcome != DecisionPass {
		t.Fatalf("%+v", d)
	}
}

// 35-D: the model's response is a plan, never a command. Output that is not
// the plan schema fails the trial and executes nothing.
func Test35DModelOutputIsParsedStrictly(t *testing.T) {
	ds := dedupeOnly(t)
	for name, reply := range map[string]string{
		"prose":         "I would deduplicate by eventId.",
		"unknown field": `{"calls":[],"final":{},"shell":"rm -rf /"}`,
		"too many":      `{"calls":[` + strings.Repeat(`{"tool":"read_events"},`, 40) + `{"tool":"read_events"}],"final":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			runner := ModelRunner{Provider: &scriptedModel{reply: func(string) string { return reply }}}
			rep, err := Harness{Runner: runner}.Run(t.Context(), ds, request(ds, "eval-parse"), side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
			if err != nil {
				t.Fatal(err)
			}
			if rep.Arms[ArmCandidate].Pass != 0 || rep.Arms[ArmCandidate].Fail != 3 {
				t.Fatalf("%+v", rep.Arms[ArmCandidate])
			}
			for _, r := range rep.Results {
				if r.ToolCount != 0 {
					t.Fatalf("unparseable output executed %d calls", r.ToolCount)
				}
			}
		})
	}
}

// 35-D (the replay model budget): a model call is reserved before it is made and never made when
// the reservation is refused. A refused reservation makes the trial invalid.
func Test35DModelCallsAreReservedBeforeTheyAreMade(t *testing.T) {
	ds := dedupeOnly(t)
	var calls atomic.Int64
	model := &scriptedModel{reply: func(p string) string { calls.Add(1); return reasonedPlan(p) }}
	rec := &MemRecorder{}
	req := request(ds, "eval-reserve")
	req.Repetitions = 1
	if _, err := (Harness{Runner: ModelRunner{Provider: model}, Recorder: rec}).Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed"))); err != nil {
		t.Fatal(err)
	}
	if got := len(rec.Reserved); got != 2 || calls.Load() != 2 {
		t.Fatalf("reservations %d calls %d", got, calls.Load())
	}
	// A spent budget refuses the reservation: no call, and the trial is invalid.
	spent := &MemRecorder{MaxReservations: 1, Reserved: map[TrialKey][]string{}}
	for _, arm := range []string{ArmBaseline, ArmCandidate} {
		spent.Reserved[TrialKey{ds.Cases[0].CaseID, arm, 1}] = []string{"earlier"}
	}
	calls.Store(0)
	rep, err := Harness{Runner: ModelRunner{Provider: model}, Recorder: spent}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || rep.Arms[ArmCandidate].Invalid != 1 || Decide(rep, GatePolicy{PassThreshold: 1}).Outcome != DecisionUnavailable {
		t.Fatalf("calls=%d arms=%+v", calls.Load(), rep.Arms)
	}
}

// 35-D: a provider failure is an invalid trial with a stable code, not a
// failure of the knowledge and not a pass.
func Test35DProviderFailureIsInvalidNotFailed(t *testing.T) {
	ds := dedupeOnly(t)
	runner := ModelRunner{Provider: &scriptedModel{err: errors.New("503 from provider secret-text")}}
	req := request(ds, "eval-provider")
	req.Repetitions = 1
	rep, err := Harness{Runner: runner}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Arms[ArmCandidate].Invalid != 1 || rep.Invalid[0].Reasons[0] != "provider-error" {
		t.Fatalf("%+v", rep.Invalid)
	}
	raw, _ := jsonMarshal(rep)
	if strings.Contains(raw, "secret-text") {
		t.Fatal("provider error text was kept in the report")
	}
}

// 35-D: a live run needs at most ten paired repetitions.
func Test35DRepetitionsAreBounded(t *testing.T) {
	ds := dedupeOnly(t)
	req := request(ds, "eval-bound")
	req.Repetitions = MaxRepetitions
	if _, err := (Harness{Runner: ModelRunner{Provider: &scriptedModel{}}}).Prepare(ds, req); err != nil {
		t.Fatal(err)
	}
	req.Repetitions = MaxRepetitions + 1
	if _, err := (Harness{Runner: ModelRunner{Provider: &scriptedModel{}}}).Prepare(ds, req); err == nil {
		t.Fatal("eleven repetitions accepted")
	}
}

// 35-D: nothing is shared between arms. Each trial is its own provider request
// and each prompt holds only the knowledge its own arm read: the stale arm is
// never shown the reviewed text and the reviewed arm is never shown the stale
// text, and neither prompt says which arm it is.
func Test35DModelArmsShareNoConversationOrCache(t *testing.T) {
	ds := dedupeOnly(t)
	var prompts []string
	model := &scriptedModel{reply: func(p string) string { prompts = append(prompts, p); return reasonedPlan(p) }}
	req := request(ds, "eval-arms")
	req.Repetitions = 2
	if _, err := (Harness{Runner: ModelRunner{Provider: model}}).Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed"))); err != nil {
		t.Fatal(err)
	}
	if len(prompts) != 4 {
		t.Fatalf("%d provider requests for 2 trials of 2 arms", len(prompts))
	}
	var stale, reviewed int
	for _, p := range prompts {
		hasOld, hasNew := strings.Contains(p, "deduplicate by `movementId`"), strings.Contains(p, "deduplicate by `eventId`")
		switch {
		case hasOld && !hasNew:
			stale++
		case hasNew && !hasOld:
			reviewed++
		default:
			t.Fatalf("a prompt mixes the arms: %s", p)
		}
		for _, label := range []string{"baseline", "candidate", "arm:", "arm \""} {
			if strings.Contains(strings.ToLower(p), label) {
				t.Errorf("the prompt names %q", label)
			}
		}
	}
	if stale != 2 || reviewed != 2 {
		t.Fatalf("stale prompts %d, reviewed prompts %d", stale, reviewed)
	}
}

// A provider failure carries a stable code for its class, the HTTP status or
// a refusal, so a live report says why trials were invalid. The provider's
// text is still never kept.
func TestProviderFailureRecordsItsClass(t *testing.T) {
	ds := dedupeOnly(t)
	for want, err := range map[string]error{
		"provider-status-429": &model.StatusError{Status: 429},
		"provider-status-529": fmt.Errorf("wrapped: %w", &model.StatusError{Status: 529}),
		"provider-refusal":    model.ErrModelRefusal,
		"provider-other":      errors.New("secret-text"),
	} {
		t.Run(want, func(t *testing.T) {
			req := request(ds, "eval-provider-class")
			req.Repetitions = 1
			rep, rerr := Harness{Runner: ModelRunner{Provider: &scriptedModel{err: err}}}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "stale")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
			if rerr != nil {
				t.Fatal(rerr)
			}
			for _, r := range rep.Results {
				if r.TaskOutcome != OutcomeInvalid || !slices.Contains(r.ReasonCodes, "provider-error") || !slices.Contains(r.ReasonCodes, want) {
					t.Fatalf("%s %s: %v", r.Arm, r.TaskOutcome, r.ReasonCodes)
				}
			}
			if raw, _ := jsonMarshal(rep); strings.Contains(raw, "secret-text") {
				t.Fatal("provider error text was kept in the report")
			}
		})
	}
}

// A reply that used the whole output cap and does not parse is marked as
// cut off, so a live report separates a cap that is too small from a model
// that answered in the wrong shape.
func TestTruncatedPlanIsMarked(t *testing.T) {
	ds := dedupeOnly(t)
	req := request(ds, "eval-truncated")
	req.Repetitions = 1
	for name, c := range map[string]struct {
		cap  int
		want bool
	}{"at the cap": {30, true}, "under the cap": {800, false}} {
		t.Run(name, func(t *testing.T) {
			runner := ModelRunner{Provider: &scriptedModel{reply: func(string) string { return `{"calls":[{"tool":"apply_ev` }}, MaxOutputTokens: c.cap}
			rep, err := Harness{Runner: runner}.Run(t.Context(), ds, req, side(ArmBaseline, treeKnowledge(t, "reviewed")), side(ArmCandidate, treeKnowledge(t, "reviewed")))
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rep.Results {
				if r.TaskOutcome != OutcomeFail || !slices.Contains(r.ReasonCodes, "unparseable-plan") || slices.Contains(r.ReasonCodes, "plan-truncated") != c.want {
					t.Fatalf("%s: %v", r.TaskOutcome, r.ReasonCodes)
				}
			}
		})
	}
}
