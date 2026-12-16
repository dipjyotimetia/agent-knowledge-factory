package learning

import (
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
)

// CorrectionClass is how feedback classification classified the feedback of one human.corrected
// event. Only the class crosses into this package: never the text.
type CorrectionClass string

// Correction classes. An event with no class has no stored text.
const (
	// ClassDurable is a learnable durable correction of workspace knowledge.
	ClassDurable CorrectionClass = "durable"
	// ClassLocal is anything else: a preference, task context, a temporary
	// exception, a review comment, an unknown or still queued statement, or one
	// that expired or was dismissed.
	ClassLocal CorrectionClass = "local"
)

// FeedbackFact is the typed summary of one classified feedback. It carries
// identifiers and enumerated values only. There is no text field.
type FeedbackFact struct {
	ID       string
	RunID    string
	ActorID  string
	URI      string
	Release  string
	Observed time.Time
}

// FeedbackTask is the task scope of a feedback signal. Feedback has no task
// kind, so the signature uses one fixed scope and never mixes with run-based
// correction signals.
const FeedbackTask = "feedback"

// FeedbackDetector turns classified durable feedback into human-correction
// signals. It is the feedback classification plug-in of the shared discovery mechanism: the same
// scanner, candidates, thresholds, quota and gap outbox apply, and it never
// opens a gap itself. Detect is pure and reads only the facts it is given.
type FeedbackDetector struct{}

// Name implements Detector.
func (FeedbackDetector) Name() string { return "feedback-correction" }

// Detect implements Detector.
func (FeedbackDetector) Detect(run Run) []Signal {
	out := make([]Signal, 0, len(run.Feedback))
	for _, f := range run.Feedback {
		out = append(out, Signal{
			Kind: KindHumanCorrection, Reason: ReasonHumanCorrection, TaskKind: FeedbackTask,
			Entity: SafeEntity(f.URI), Release: SafeRelease(f.Release),
			RunID: f.RunID, ActorID: f.ActorID, EventID: f.ID, OccurredAt: f.Observed,
			Counted: true, HasCorrection: true, Severity: SeverityMedium,
		})
	}
	return out
}

// FeedbackRun builds the pseudo-run that carries one feedback to the detectors.
// The summary holds the run and actor only.
func FeedbackRun(f FeedbackFact) Run {
	return Run{Summary: experience.Summary{RunID: f.RunID, ActorID: f.ActorID, Status: "completed"}, Feedback: []FeedbackFact{f}}
}
