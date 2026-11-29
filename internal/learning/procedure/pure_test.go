package procedure_test

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
)

func reduce(t *testing.T, run learningtest.Run) procedure.Observation {
	t.Helper()
	sum, events := run.Stored("pure", "p-")
	return procedure.Reduce(procedure.NewPolicy(tools()), learning.NewRun(sum, events))
}

// 30-A: a run that passed an independent check is a success with a stable
// shape. Retries that did not contribute and duplicate delivery add nothing.
func Test30AVerifiedRunIsASuccessAndRetriesAreDropped(t *testing.T) {
	obs := reduce(t, verified("r1", "qe-1", 10))
	if obs.Role != procedure.RoleSuccess || obs.Excluded != "" || len(obs.Steps) != 2 || obs.OutcomeProofID != "check-r1" {
		t.Fatalf("observation = %+v", obs)
	}
	if obs.Steps[0].Tool != "validate_event_schema" || obs.Steps[0].Purpose != "validate_schema" || obs.Steps[0].ParamSchema != "movement_event_v1" ||
		len(obs.Steps[1].After) != 1 || obs.Steps[1].After[0] != 0 {
		t.Fatalf("shape = %+v", obs.Steps)
	}
	// A failed call that a later call of the same tool replaced did not
	// contribute. The run has the same pattern as one without it.
	retried := verified("r2", "qe-2", 20)
	retried.Steps = []learningtest.Step{{Tool: "validate_event_schema", Outcome: "failure", Error: "timeout"}, {Tool: "validate_event_schema"}, {Tool: "check_dedupe_key"}}
	again := reduce(t, retried)
	if again.Role != procedure.RoleSuccess || again.Signature != obs.Signature || len(again.Steps) != 2 {
		t.Fatalf("retried run = %+v want signature %s", again, obs.Signature)
	}
}

// 30-A: the signature does not depend on the run, the actor, the time or the
// name a tool was reported under. It does depend on the order and the scope.
func Test30AStableSignatureUnderAliasesAndOrdering(t *testing.T) {
	base := reduce(t, verified("r1", "qe-1", 10))
	aliased := verified("r9", "other-actor", 500, "avro-validate", "check_dedupe_key")
	if got := reduce(t, aliased); got.Signature != base.Signature || got.Pattern != base.Pattern {
		t.Fatalf("an alias changed the signature: %s vs %s", got.Signature, base.Signature)
	}
	if got := reduce(t, verified("r8", "qe-1", 10, "Schema.Check", "check_dedupe_key")); got.Signature != base.Signature {
		t.Fatal("a differently cased alias changed the signature")
	}
	// Observed order is a different procedure unless a dependency graph says
	// the order does not matter.
	if got := reduce(t, verified("r7", "qe-1", 10, "check_dedupe_key", "validate_event_schema")); got.Signature == base.Signature {
		t.Fatal("a different order must be a different procedure")
	}
	// A different task or scope is a different procedure.
	other := verified("r6", "qe-1", 10)
	other.Task = "event-publishing"
	if got := reduce(t, other); got.Signature == base.Signature {
		t.Fatal("a different task shares a signature")
	}
	narrow := verified("r5", "qe-1", 10)
	narrow.Used = []string{"kb://banking/events/movement-fields"}
	if got := reduce(t, narrow); got.Signature == base.Signature {
		t.Fatal("a different cited entity shares a signature")
	}
	// Two steps that both depend only on a first step have no order between
	// them. The explicit parents prove it, so either order is one pattern.
	ab := verified("r4", "qe-1", 10)
	ab.Steps = []learningtest.Step{{Tool: "run_tests", Span: "root"}, {Tool: "lint_events", Span: "a", Parent: "root"}, {Tool: "check_dedupe_key", Span: "b", Parent: "root"}}
	ba := verified("r3", "qe-1", 10)
	ba.Steps = []learningtest.Step{{Tool: "run_tests", Span: "root"}, {Tool: "check_dedupe_key", Span: "b", Parent: "root"}, {Tool: "lint_events", Span: "a", Parent: "root"}}
	x, y := reduce(t, ab), reduce(t, ba)
	if x.Role != procedure.RoleSuccess || x.Signature != y.Signature {
		t.Fatalf("explicit siblings should be one pattern: %+v %+v", x.Steps, y.Steps)
	}
	// The same calls with no explicit parent are an ordered chain.
	plainAB, plainBA := verified("r2", "qe-1", 10, "run_tests", "lint_events", "check_dedupe_key"), verified("r1", "qe-1", 10, "run_tests", "check_dedupe_key", "lint_events")
	if reduce(t, plainAB).Signature == reduce(t, plainBA).Signature {
		t.Fatal("order without a dependency graph must stay distinct")
	}
}

// 30-B: a model's own report of success, an unknown outcome, a tool that is not
// allowed, a failed objective check and a cancelled run are each refused.
func Test30BRunsWithoutObjectiveProofAreNotEvidence(t *testing.T) {
	selfReported := verified("a", "qe-1", 10)
	selfReported.Check = ""
	unknown := verified("b", "qe-1", 10)
	unknown.Outcome, unknown.Check = "unknown", ""
	cancelled := verified("c", "qe-1", 10)
	cancelled.Outcome, cancelled.Check = "cancelled", ""
	noOutcome := verified("d", "qe-1", 10)
	noOutcome.Outcome, noOutcome.Check = "", ""
	unknownTool := verified("e", "qe-1", 10, "validate_event_schema", "mystery_tool")
	privileged := verified("f", "qe-1", 10, "validate_event_schema", "export_all_rows")
	unrecovered := verified("g", "qe-1", 10)
	unrecovered.Steps = []learningtest.Step{{Tool: "validate_event_schema", Outcome: "failure", Error: "bad"}, {Tool: "check_dedupe_key"}}
	noTask := verified("h", "qe-1", 10)
	noTask.Task = ""
	disagree := verified("i", "qe-1", 10)
	disagree.Outcome = "failure"
	cases := []struct {
		name string
		run  learningtest.Run
		role procedure.Role
		why  procedure.Exclusion
	}{
		{"self-reported success", selfReported, procedure.RoleNone, procedure.ExcludedSelfReported},
		{"unknown outcome", unknown, procedure.RoleNone, procedure.ExcludedOutcome},
		{"cancelled", cancelled, procedure.RoleNone, procedure.ExcludedCancelled},
		{"no completion event", noOutcome, procedure.RoleNone, procedure.ExcludedIncomplete},
		{"tool not on the allowlist", unknownTool, procedure.RoleNone, procedure.ExcludedUnknownTool},
		{"privileged tool", privileged, procedure.RoleNone, procedure.ExcludedPrivileged},
		{"a failure nothing replaced", unrecovered, procedure.RoleNone, procedure.ExcludedToolFailure},
		{"no task kind", noTask, procedure.RoleNone, procedure.ExcludedNoTask},
		{"the check passed and the agent said failure", disagree, procedure.RoleNone, procedure.ExcludedInconsistent},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			obs := reduce(t, c.run)
			if obs.Role != c.role || obs.Excluded != c.why {
				t.Fatalf("role=%q excluded=%q, want %q %q", obs.Role, obs.Excluded, c.role, c.why)
			}
			if det := (procedure.Detector{Policy: procedure.NewPolicy(tools())}); len(det.Detect(learningRun(t, c.run))) != 0 {
				t.Fatal("the detector emitted a signal for a run that is not evidence")
			}
		})
	}
	// A failed objective check is not support. It is a counterexample.
	failed := verified("z", "qe-1", 10)
	failed.Outcome, failed.Check = "failure", "failure"
	obs := reduce(t, failed)
	if obs.Role != procedure.RoleCounterexample || obs.CounterKind != procedure.CounterCheckFailed {
		t.Fatalf("failed check = %+v", obs)
	}
	if det := (procedure.Detector{Policy: procedure.NewPolicy(tools())}); len(det.Detect(learningRun(t, failed))) != 0 {
		t.Fatal("a counterexample must not be a signal")
	}
	// A durable human correction of an otherwise successful run argues against
	// the pattern. A correction classified as local does not.
	corrected := verified("y", "qe-1", 10)
	corrected.Corrections, corrected.CorrectionText = 1, "synthetic"
	if got := reduce(t, corrected); got.Role != procedure.RoleCounterexample || got.CounterKind != procedure.CounterHumanCorrect {
		t.Fatalf("corrected run = %+v", got)
	}
	sum, events := corrected.Stored("pure", "p-")
	run := learning.NewRun(sum, events)
	run.Corrections = map[string]learning.CorrectionClass{}
	for _, ev := range events {
		if ev.Type == "human.corrected" {
			run.Corrections[ev.ID] = learning.ClassLocal
		}
	}
	if got := procedure.Reduce(procedure.NewPolicy(tools()), run); got.Role != procedure.RoleSuccess {
		t.Fatalf("a local preference should not block: %+v", got)
	}
}

func learningRun(t *testing.T, run learningtest.Run) learning.Run {
	t.Helper()
	sum, events := run.Stored("pure", "p-")
	return learning.NewRun(sum, events)
}

// 30-B: configuration cannot allow a privileged action, whatever the name or
// alias, and normalisation cannot be used to hide one.
func Test30BPrivilegedToolsCannotBeAllowlisted(t *testing.T) {
	for _, name := range []string{"delete_rows", "Export-Data", "sudo_run", "bypass_auth", "dump.table", "grant_access", "read_secret", "RAW_payload"} {
		cfg := learningConfig()
		cfg.ProcedureTools = append(cfg.ProcedureTools, configTool(name))
		if err := cfg.Validate(); err == nil {
			t.Errorf("%q was accepted as an allowed tool", name)
		}
		if _, class := procedure.NewPolicy(append(tools(), configTool(name))).Resolve(name); class != procedure.ToolPrivileged {
			t.Errorf("%q resolved to %v", name, class)
		}
	}
	cfg := learningConfig()
	cfg.ProcedureTools[0].Aliases = append(cfg.ProcedureTools[0].Aliases, "drop-table")
	if err := cfg.Validate(); err == nil {
		t.Error("a privileged alias was accepted")
	}
	if _, class := procedure.NewPolicy(tools()).Resolve("never-configured"); class != procedure.ToolUnknown {
		t.Error("an unlisted tool must be unknown, not allowed")
	}
}
