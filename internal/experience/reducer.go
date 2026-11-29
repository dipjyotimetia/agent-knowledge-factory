package experience

import (
	"sort"
	"time"
)

// Summary is the deterministic reduction of one run's immutable events. It is
// rebuildable from the events and is never an assertion that the task
// succeeded: Outcome is the best-supported client claim and OutcomeSource says
// how it was established. A run with no completion event is in_progress, not
// successful. The summary has no free text.
type Summary struct {
	WorkspaceID    string `json:"-"`
	RunID          string `json:"run_id"`
	ActorID        string `json:"actor_id"`
	ReducerVersion int    `json:"reducer_version"`

	Status   string   `json:"status"`
	Complete bool     `json:"complete"`
	Missing  []string `json:"missing,omitempty"`

	Outcome         Outcome       `json:"outcome"`
	OutcomeSource   OutcomeSource `json:"outcome_source"`
	ReportedOutcome Outcome       `json:"reported_outcome"`
	CheckRef        string        `json:"check_ref,omitempty"`

	TaskKind          string `json:"task_kind,omitempty"`
	AgentVersion      string `json:"agent_version"`
	Model             string `json:"model"`
	ToolConfigVersion string `json:"tool_config_version"`
	ActiveRevision    string `json:"active_revision"`

	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	FirstOccurredAt time.Time  `json:"first_occurred_at"`
	LastOccurredAt  time.Time  `json:"last_occurred_at"`
	FirstReceivedAt time.Time  `json:"first_received_at"`
	LastReceivedAt  time.Time  `json:"last_received_at"`
	DurationMS      *int64     `json:"duration_ms,omitempty"`

	EventCount         int      `json:"event_count"`
	ToolCalls          int      `json:"tool_calls"`
	ToolFailures       int      `json:"tool_failures"`
	Corrections        int      `json:"corrections"`
	KnowledgeRetrieved int      `json:"knowledge_retrieved"`
	KnowledgeUsed      int      `json:"knowledge_used"`
	KnowledgeRevisions []string `json:"knowledge_revisions,omitempty"`
	InputTokens        int64    `json:"input_tokens"`
	OutputTokens       int64    `json:"output_tokens"`

	// CompletionConflict is set when more than one run.completed disagrees on
	// the outcome. The earliest completion in canonical order stays terminal and
	// consumers must not treat a conflicted run as a clean signal.
	CompletionConflict bool `json:"completion_conflict"`
	StartConflict      bool `json:"start_conflict"`
	// SequenceConflicts counts sequence numbers shared by different event types.
	SequenceConflicts int `json:"sequence_conflicts"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Order sorts events by the canonical order: sequence, then occurred_at, then
// event type, then client event ID. Delivery order and received_at are not
// inputs, so reordered or duplicated delivery cannot change the result. Go map
// iteration order is never used.
func Order(events []StoredEvent) {
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i], events[j]
		switch {
		case a.Sequence != b.Sequence:
			return a.Sequence < b.Sequence
		case !a.OccurredAt.Equal(b.OccurredAt):
			return a.OccurredAt.Before(b.OccurredAt)
		case a.Type.rank() != b.Type.rank():
			return a.Type.rank() < b.Type.rank()
		default:
			return a.ClientEventID < b.ClientEventID
		}
	})
}

// Reduce computes the summary of one run's events. All events must belong to
// the same workspace, actor and run. now is the update time recorded on the
// summary; it does not influence any other field.
func Reduce(workspaceID, actorID, runID string, in []StoredEvent, now time.Time) Summary {
	events := append([]StoredEvent(nil), in...)
	Order(events)
	s := Summary{
		WorkspaceID: workspaceID, RunID: runID, ActorID: actorID, ReducerVersion: ReducerVersion,
		Outcome: OutcomeUnknown, OutcomeSource: SourceNone, ReportedOutcome: OutcomeUnknown,
		AgentVersion: Unknown, Model: Unknown, ToolConfigVersion: Unknown, ActiveRevision: Unknown,
		UpdatedAt: now,
	}
	if len(events) == 0 {
		s.Status, s.Missing = "in_progress", []string{string(TypeRunStarted), string(TypeRunCompleted)}
		return s
	}
	revisions := map[string]struct{}{}
	typesAtSequence := map[int64]map[EventType]struct{}{}
	var started, completed *StoredEvent
	for i := range events {
		ev := &events[i]
		s.EventCount++
		if i == 0 || ev.OccurredAt.Before(s.FirstOccurredAt) {
			s.FirstOccurredAt = ev.OccurredAt
		}
		if ev.OccurredAt.After(s.LastOccurredAt) {
			s.LastOccurredAt = ev.OccurredAt
		}
		if i == 0 || ev.ReceivedAt.Before(s.FirstReceivedAt) {
			s.FirstReceivedAt = ev.ReceivedAt
		}
		if ev.ReceivedAt.After(s.LastReceivedAt) {
			s.LastReceivedAt = ev.ReceivedAt
		}
		if ev.ExpiresAt.After(s.ExpiresAt) {
			s.ExpiresAt = ev.ExpiresAt
		}
		if s.TaskKind == "" {
			s.TaskKind = ev.TaskKind
		}
		if typesAtSequence[ev.Sequence] == nil {
			typesAtSequence[ev.Sequence] = map[EventType]struct{}{}
		}
		typesAtSequence[ev.Sequence][ev.Type] = struct{}{}
		addTokens(&s, ev)
		switch ev.Type {
		case TypeRunStarted:
			if started == nil {
				started = ev
			} else if !sameStartAttributes(ev.Attributes, started.Attributes) {
				s.StartConflict = true
			}
		case TypeKnowledgeRetrieved, TypeKnowledgeUsed:
			if ev.Type == TypeKnowledgeRetrieved {
				s.KnowledgeRetrieved += len(ev.Refs)
			} else {
				s.KnowledgeUsed += len(ev.Refs)
			}
			for _, ref := range ev.Refs {
				revisions[ref.ReleaseSHA] = struct{}{}
			}
		case TypeToolCompleted:
			s.ToolCalls++
			if ev.Outcome == OutcomeFailure {
				s.ToolFailures++
			}
		case TypeHumanCorrected:
			s.Corrections++
		case TypeRunCompleted:
			if completed == nil {
				completed = ev
			} else if completionOutcome(*ev) != completionOutcome(*completed) {
				s.CompletionConflict = true
			}
		}
	}
	for _, types := range typesAtSequence {
		if len(types) > 1 {
			s.SequenceConflicts++
		}
	}
	for revision := range revisions {
		s.KnowledgeRevisions = append(s.KnowledgeRevisions, revision)
	}
	sort.Strings(s.KnowledgeRevisions)
	if started != nil {
		t := started.OccurredAt
		s.StartedAt = &t
		s.AgentVersion = orUnknown(started.Attributes.AgentVersion)
		s.Model = orUnknown(started.Attributes.Model)
		s.ToolConfigVersion = orUnknown(started.Attributes.ToolConfigVersion)
		s.ActiveRevision = orUnknown(started.Attributes.ActiveRevision)
		if started.TaskKind != "" {
			s.TaskKind = started.TaskKind
		}
	} else {
		s.Missing = append(s.Missing, string(TypeRunStarted))
	}
	s.Status = "in_progress"
	if completed != nil {
		t := completed.OccurredAt
		s.CompletedAt = &t
		s.Status = "completed"
		s.ReportedOutcome = orOutcome(completed.Outcome)
		s.Outcome, s.OutcomeSource, s.CheckRef = completionOutcome(*completed), SourceNone, ""
		switch {
		case completed.Attributes.CheckRef != "":
			s.OutcomeSource, s.CheckRef = SourceIndependentCheck, completed.Attributes.CheckRef
		case s.Outcome != OutcomeUnknown:
			s.OutcomeSource = SourceAgentReported
		}
	} else {
		s.Missing = append(s.Missing, string(TypeRunCompleted))
	}
	s.Complete = started != nil && completed != nil
	if s.Complete {
		if d := completed.OccurredAt.Sub(started.OccurredAt).Milliseconds(); d >= 0 {
			s.DurationMS = &d
		}
	}
	return s
}

func addTokens(s *Summary, ev *StoredEvent) {
	if ev.InputTokens != nil {
		s.InputTokens += *ev.InputTokens
	}
	if ev.OutputTokens != nil {
		s.OutputTokens += *ev.OutputTokens
	}
}

// completionOutcome prefers an independent check result over the agent's own
// claim. Neither is verified by the factory.
func completionOutcome(ev StoredEvent) Outcome {
	if ev.Attributes.CheckRef != "" && ev.Attributes.CheckOutcome != "" {
		return ev.Attributes.CheckOutcome
	}
	return orOutcome(ev.Outcome)
}

func orOutcome(o Outcome) Outcome {
	if o == "" {
		return OutcomeUnknown
	}
	return o
}

func orUnknown(v string) string {
	if v == "" {
		return Unknown
	}
	return v
}

func sameStartAttributes(a, b Attributes) bool {
	return a.AgentVersion == b.AgentVersion && a.Model == b.Model &&
		a.ToolConfigVersion == b.ToolConfigVersion && a.ActiveRevision == b.ActiveRevision
}
