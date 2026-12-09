// Package gaps stores gap reports. The memory implementation is for MCP tests
// and for a process that has not opened Postgres. It does not de-duplicate.
package gaps

import (
	"context"
	"errors"
	"sync"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/google/uuid"
)

// ErrNotFound means the gap is not in this workspace.
var ErrNotFound = errors.New("gap not found")

// Memory is a process-local gap store.
type Memory struct {
	mu       sync.Mutex
	gaps     map[string]domain.Gap
	agents   map[string]string
	feedback map[string]domain.Feedback
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{gaps: map[string]domain.Gap{}, agents: map[string]string{}, feedback: map[string]domain.Feedback{}}
}

// Report validates and stores a gap in state "new", as Service.Report does.
func (m *Memory) Report(ctx context.Context, report domain.GapReport, agentID string) (domain.Gap, error) {
	return m.ReportAs(ctx, report, agentID, auth.Principal{WorkspaceID: report.WorkspaceID})
}

// ReportAs validates and stores a gap for an authenticated principal. It
// applies the gates of Service.ReportAs: the principal's workspace must be the
// report's, a report holding a secret is refused with ErrSecret, and personal
// data is redacted before the gap is stored.
func (m *Memory) ReportAs(_ context.Context, report domain.GapReport, agentID string, principal auth.Principal) (domain.Gap, error) {
	if err := domain.ValidateReport(report); err != nil {
		return domain.Gap{}, err
	}
	if principal.WorkspaceID != report.WorkspaceID || report.TraceRef != nil {
		return domain.Gap{}, traces.ErrNotFound
	}
	agentID, err := AgentKey(principal, agentID)
	if err != nil {
		return domain.Gap{}, err
	}
	if len(scanReport(report)) > 0 {
		return domain.Gap{}, ErrSecret
	}
	report, _ = redactReport(report)
	gap := domain.Gap{
		ID:               uuid.NewString(),
		State:            "new",
		ReportedSeverity: report.Severity,
		Report:           report,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gaps[gap.ID] = gap
	m.agents[gap.ID] = agentID
	return gap, nil
}

// Status returns a gap only when it belongs to workspaceID.
func (m *Memory) Status(_ context.Context, workspaceID, id string) (domain.Gap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gap, ok := m.gaps[id]
	if !ok || gap.Report.WorkspaceID != workspaceID {
		return domain.Gap{}, ErrNotFound
	}
	return gap, nil
}

// StatusForAgent returns a gap only when workspaceID matches and agentID filed
// it. Another agent's gap is indistinguishable from a missing gap.
func (m *Memory) StatusForAgent(_ context.Context, workspaceID, id, agentID string) (domain.Gap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gap, ok := m.gaps[id]
	if !ok || gap.Report.WorkspaceID != workspaceID || agentID == "" || m.agents[id] != agentID {
		return domain.Gap{}, ErrNotFound
	}
	return gap, nil
}

// FeedbackAs stores an observation for an authenticated principal.
func (m *Memory) FeedbackAs(ctx context.Context, fb domain.Feedback, principal auth.Principal) (feedback.Ack, error) {
	if principal.WorkspaceID != fb.WorkspaceID {
		return feedback.Ack{}, ErrNotFound
	}
	id, err := m.Feedback(ctx, fb)
	return feedback.Ack{ID: id, Status: feedback.StatusNew}, err
}

// Feedback stores an observation and returns its id.
func (m *Memory) Feedback(_ context.Context, fb domain.Feedback) (string, error) {
	if err := domain.ValidateWorkspaceID(fb.WorkspaceID); err != nil {
		return "", err
	}
	if fb.KnowledgeURI == "" || fb.Revision == "" || fb.Observation == "" {
		return "", errors.New("feedback is missing a required field")
	}
	id := uuid.NewString()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.feedback[id] = fb
	return id, nil
}
