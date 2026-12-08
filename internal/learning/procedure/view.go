package procedure

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/jackc/pgx/v5"
)

// ViewForGap returns the curator view of the procedure candidate behind a gap.
// found is false for a gap that was not made from a procedure candidate, and
// for a gap of another workspace, which row-level security hides.
func (s Store) ViewForGap(ctx context.Context, gapID string) (view curator.ProcedureView, found bool, err error) {
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		id, err := candidateForGap(ctx, tx, s.Workspace, gapID)
		if err != nil || id == "" {
			return err
		}
		c, err := loadCandidate(ctx, tx, s.Workspace, id)
		if err != nil {
			return err
		}
		view, found = ToView(c), true
		return nil
	})
	if err != nil {
		return view, found, fmt.Errorf("procedure view for gap: %w", err)
	}
	return view, found, nil
}

// IsProcedureGap reports whether a gap was made from a procedure candidate.
func (s Store) IsProcedureGap(ctx context.Context, gapID string) (bool, error) {
	var found bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		id, err := candidateForGap(ctx, tx, s.Workspace, gapID)
		found = id != ""
		return err
	})
	if err != nil {
		return found, fmt.Errorf("find procedure gap: %w", err)
	}
	return found, nil
}

// ToView converts a candidate to the curator's view of it.
func ToView(c Candidate) curator.ProcedureView {
	v := curator.ProcedureView{
		CandidateID: c.CandidateID, TaskKind: c.TaskKind, Scope: c.Scope, Entities: append([]string{}, c.Entities...),
		SupportRuns: c.DistinctSuccessRuns, DistinctActors: c.DistinctActors, Counterexamples: c.FailureCounterexamples,
		Competing: c.Competing, SuccessLowerPct: c.SuccessLowerPct, Escalated: c.Escalated,
		ExistingSkillRefs: append([]string{}, c.ExistingSkillRefs...), Note: c.Note,
	}
	for _, st := range c.Steps {
		v.Steps = append(v.Steps, curator.ProcedureStep{Index: st.Index, Tool: st.Tool, Purpose: st.Purpose, ParamSchema: st.ParamSchema, After: st.After})
	}
	return v
}
