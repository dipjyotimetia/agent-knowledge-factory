package curator

import (
	"context"
	"slices"
	"sync"
	"time"
)

// MemoryLedger is an in-process Ledger with the same atomic caps, idempotent
// reservations and replay rules as the PostgreSQL ledger. It backs unit
// tests and dry runs. A restart is simulated by reusing the value.
type MemoryLedger struct {
	mu      sync.Mutex
	state   map[string]*memAttempt
	Appends int
}

type memAttempt struct {
	st       BudgetState
	keys     map[string]bool
	actions  []Action
	decision *ProposalDecision
}

// NewMemoryLedger returns an empty ledger.
func NewMemoryLedger() *MemoryLedger { return &MemoryLedger{state: map[string]*memAttempt{}} }

func (m *MemoryLedger) attempt(ic InvestigationContext) (*memAttempt, bool) {
	a, ok := m.state[ic.WorkspaceID+"/"+ic.AttemptID]
	return a, ok
}

// Begin implements Ledger.
func (m *MemoryLedger) Begin(_ context.Context, ic InvestigationContext, now time.Time) (BudgetState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.attempt(ic); ok {
		return a.st, nil
	}
	b := ic.Budget.Normalize()
	a := &memAttempt{st: BudgetState{Limits: b, StartedAt: now, DeadlineAt: now.Add(b.MaxWall)}, keys: map[string]bool{}}
	m.state[ic.WorkspaceID+"/"+ic.AttemptID] = a
	return a.st, nil
}

// Reserve implements Ledger.
func (m *MemoryLedger) Reserve(_ context.Context, ic InvestigationContext, r Reservation) (BudgetState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempt(ic)
	if !ok {
		return BudgetState{}, ErrNotFound
	}
	if a.keys[r.Key] {
		return a.st, nil
	}
	u, l := a.st.Used, a.st.Limits
	reason := ""
	switch {
	case u.Overage:
		reason = ExhaustedOverage
	case !r.Now.Before(a.st.DeadlineAt):
		reason = ExhaustedWall
	case u.ModelCalls+r.ModelCalls > l.MaxModelCalls:
		reason = ExhaustedModelCalls
	case u.SourceFetches+r.SourceFetches > l.MaxSourceFetches:
		reason = ExhaustedSourceFetches
	case u.ToolSteps+r.ToolSteps > l.MaxToolSteps:
		reason = ExhaustedToolSteps
	case u.Tokens+r.Tokens > int64(l.MaxTokens):
		reason = ExhaustedTokens
	case u.EvidenceBytes+r.EvidenceBytes > int64(l.MaxEvidenceBytes):
		reason = ExhaustedEvidenceBytes
	}
	if reason != "" {
		if a.st.Used.Exhausted == "" {
			a.st.Used.Exhausted = reason
		}
		return a.st, &ExhaustedError{Reason: reason}
	}
	a.keys[r.Key] = true
	a.st.Used.ModelCalls += r.ModelCalls
	a.st.Used.SourceFetches += r.SourceFetches
	a.st.Used.ToolSteps += r.ToolSteps
	a.st.Used.Tokens += r.Tokens
	a.st.Used.EvidenceBytes += r.EvidenceBytes
	return a.st, nil
}

// Settle implements Ledger.
func (m *MemoryLedger) Settle(_ context.Context, ic InvestigationContext, s Settlement) (BudgetState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempt(ic)
	if !ok {
		return BudgetState{}, ErrNotFound
	}
	key := "settle:" + s.Key
	if a.keys[key] {
		return a.st, nil
	}
	a.keys[key] = true
	a.st.Used.Tokens = max(0, a.st.Used.Tokens+s.TokenDelta)
	if s.Overage {
		a.st.Used.Overage = true
	}
	return a.st, nil
}

// Append implements Ledger.
func (m *MemoryLedger) Append(_ context.Context, ic InvestigationContext, act Action) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempt(ic)
	if !ok {
		return ErrNotFound
	}
	for _, have := range a.actions {
		if have.Step == act.Step && have.Kind == act.Kind && have.Try == act.Try {
			return nil
		}
	}
	a.actions = append(a.actions, act)
	m.Appends++
	return nil
}

// Actions implements Ledger.
func (m *MemoryLedger) Actions(_ context.Context, ic InvestigationContext) ([]Action, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempt(ic)
	if !ok {
		return nil, nil
	}
	return slices.Clone(a.actions), nil
}

// Decision implements Ledger.
func (m *MemoryLedger) Decision(_ context.Context, ic InvestigationContext) (ProposalDecision, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.attempt(ic); ok && a.decision != nil {
		return *a.decision, true, nil
	}
	return ProposalDecision{}, false, nil
}

// SaveDecision implements Ledger.
func (m *MemoryLedger) SaveDecision(_ context.Context, ic InvestigationContext, d ProposalDecision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.attempt(ic)
	if !ok {
		return ErrNotFound
	}
	if a.decision == nil {
		a.decision = &d
	}
	return nil
}

// State returns the current budget row, for tests.
func (m *MemoryLedger) State(ic InvestigationContext) BudgetState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.attempt(ic); ok {
		return a.st
	}
	return BudgetState{}
}

// Rows returns every appended action, for tests.
func (m *MemoryLedger) Rows(ic InvestigationContext) []Action {
	// cannot fail: the in-memory Actions never returns an error and ignores
	// its context.
	rows, _ := m.Actions(context.Background(), ic)
	return rows
}
