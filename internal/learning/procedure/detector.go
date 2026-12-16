package procedure

import (
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
)

// Detector is the procedure mining plug-in of the shared learning discovery scanner. It emits one
// counted signal for a run that is a verified success of a pattern, and
// nothing else. Counterexamples and exclusions are not signals: they are
// recorded by the Hook, because they must be able to block a candidate that no
// new success touches.
//
// Detect is pure. The scanner attaches the signal to the candidate of its
// signature, once per event, so a re-delivered or re-scanned run cannot count
// twice.
type Detector struct {
	Policy Policy
}

// Name implements learning.Detector.
func (Detector) Name() string { return "procedure-success" }

// Detect implements learning.Detector.
func (d Detector) Detect(run learning.Run) []learning.Signal {
	obs := Reduce(d.Policy, run)
	if obs.Role != RoleSuccess {
		return nil
	}
	return []learning.Signal{{
		Kind: learning.KindProcedureOpportunity, Reason: learning.ReasonProcedureProven, TaskKind: obs.TaskKind,
		Entity: Entity(obs.Pattern), Release: obs.ReleaseID, RunID: obs.RunID, ActorID: obs.ActorID,
		EventID: obs.EventID, OccurredAt: obs.ObservedAt, Counted: true, Severity: learning.SeverityLow,
	}}
}
