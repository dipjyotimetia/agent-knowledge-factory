package workflows

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
)

// Agentic wires the bounded curator (the agentic curator) into one investigation attempt.
// It is used only from activities. Provider may be nil, which leaves the
// configured deterministic extractors as the only proposal source.
type Agentic struct {
	Store    investigation.Store
	Provider curator.Completer
	Policy   curator.ModelPolicy
	Budget   curator.Budget
	Paths    curator.PathPolicy
	Registry *curator.Registry
	// Procedures is the deterministic synthesis of skills from mined procedures
	// (procedure mining) and ProcedureSource supplies the view of the candidate behind a
	// gap. Both nil leaves procedure gaps to the model alone.
	Procedures      curator.ProcedureSynth
	ProcedureSource ProcedureSource
	// Ledger overrides the PostgreSQL ledger. Tests use it to inject a crash.
	Ledger func(investigation.Store) curator.Ledger
	Clock  func() time.Time
	Sleep  func(context.Context, time.Duration) error
}

// ProcedureSource returns the curator view of a gap's procedure candidate.
// *procedure.Store is the production implementation.
type ProcedureSource interface {
	ViewForGap(ctx context.Context, gapID string) (curator.ProcedureView, bool, error)
	IsProcedureGap(ctx context.Context, gapID string) (bool, error)
}

// attemptBackend is the curator's only view of stored data. It is built from
// values the activity already holds for this attempt, so it can read nothing
// outside the attempt: the evidence list, the pinned tree and the gap.
type attemptBackend struct {
	store     investigation.Store
	in        investigation.Input
	gap       domain.Gap
	base      string
	files     map[string]string
	evidence  map[string]curator.Evidence
	order     []string
	snapshots map[string]string
	procedure ProcedureSource
	withdrawn map[string]bool
}

var (
	_ curator.Backend         = (*attemptBackend)(nil)
	_ curator.ProcedureReader = (*attemptBackend)(nil)
)

// Procedure returns the view of the procedure candidate behind this attempt's
// gap, and nothing for another gap.
func (b *attemptBackend) Procedure(ctx context.Context, ic curator.InvestigationContext) (curator.ProcedureView, bool, error) {
	if err := b.scoped(ic); err != nil {
		return curator.ProcedureView{}, false, err
	}
	if b.procedure == nil {
		return curator.ProcedureView{}, false, nil
	}
	return b.procedure.ViewForGap(ctx, b.in.GapID)
}

func (b *attemptBackend) scoped(ic curator.InvestigationContext) error {
	if ic.WorkspaceID != b.in.WorkspaceID || ic.AttemptID != b.in.AttemptID || ic.GapID != b.in.GapID || ic.BaseReleaseID != b.in.BaseReleaseID {
		return curator.ErrDenied
	}
	return nil
}

func (b *attemptBackend) Gap(_ context.Context, ic curator.InvestigationContext) (curator.GapView, error) {
	if err := b.scoped(ic); err != nil {
		return curator.GapView{}, err
	}
	r := b.gap.Report
	view := curator.GapView{ID: b.gap.ID, Category: r.Category, Summary: r.Summary, Observed: r.Observed, Expected: r.Expected, KnowledgeRefs: r.KnowledgeRefs}
	if r.Suggested != nil {
		view.Suggested = &curator.Edit{Path: r.Suggested.Path, Old: r.Suggested.Old, New: r.Suggested.New}
	}
	return view, nil
}

func (b *attemptBackend) Base(_ context.Context, ic curator.InvestigationContext) (curator.BaseView, error) {
	if err := b.scoped(ic); err != nil {
		return curator.BaseView{}, err
	}
	// Items whose source is no longer shareable are not shown to the curator or
	// a model. The digest stays that of the full tree so staleness checks hold.
	visible := b.files
	if len(b.withdrawn) > 0 {
		visible = make(map[string]string, len(b.files))
		for path, body := range b.files {
			if !b.withdrawn[path] {
				visible[path] = body
			}
		}
	}
	return curator.BaseView{SHA: b.base, TreeDigest: publish.TreeDigest(b.files), Files: visible}, nil
}

func (b *attemptBackend) Sources(_ context.Context, ic curator.InvestigationContext) ([]curator.SourceDescriptor, error) {
	if err := b.scoped(ic); err != nil {
		return nil, err
	}
	out := make([]curator.SourceDescriptor, 0, len(b.order))
	for _, id := range b.order {
		ev := b.evidence[id]
		out = append(out, curator.SourceDescriptor{ID: ev.ID, SnapshotID: b.snapshots[ev.ID], Location: ev.Location, Revision: ev.Revision,
			Digest: ev.Digest, Classification: ev.Classification, Trust: curator.Trust(ev.Classification), Scope: "workspace",
			Bytes: len(ev.Content), ContentAvailable: curator.Authoritative(ev)})
	}
	return out, nil
}

func (b *attemptBackend) Evidence(_ context.Context, ic curator.InvestigationContext, id string) (curator.Evidence, error) {
	if err := b.scoped(ic); err != nil {
		return curator.Evidence{}, err
	}
	for _, allowed := range ic.AllowedSourceIDs {
		if allowed == id {
			if ev, ok := b.evidence[id]; ok {
				return ev, nil
			}
		}
	}
	return curator.Evidence{}, curator.ErrDenied
}

func (b *attemptBackend) Experience(ctx context.Context, ic curator.InvestigationContext, id string) (curator.ExperienceView, error) {
	if err := b.scoped(ic); err != nil {
		return curator.ExperienceView{}, err
	}
	return b.store.ReadExperience(ctx, b.in, id)
}

func (b *attemptBackend) Feedback(ctx context.Context, ic curator.InvestigationContext, id string) (curator.FeedbackView, error) {
	if err := b.scoped(ic); err != nil {
		return curator.FeedbackView{}, err
	}
	return b.store.ReadFeedback(ctx, b.in, id)
}

// investigate runs the bounded curator for this attempt and returns the
// proposal in the shared shape. The structured decision is recorded by the
// curator's ledger.
func (t *attempt) investigate(ctx context.Context, gap domain.Gap, base string, files map[string]string) (curator.ProposalDecision, error) {
	s, a, in := t.steps, t.agentic, t.in
	experience, feedback, err := a.Store.CuratorScope(ctx, in)
	if err != nil {
		return curator.ProposalDecision{}, err
	}
	snapshots, err := a.Store.EvidenceSnapshots(ctx, in)
	if err != nil {
		return curator.ProposalDecision{}, err
	}
	withdrawn, err := a.Store.WithdrawnPaths(ctx, in.BaseReleaseID)
	if err != nil {
		return curator.ProposalDecision{}, err
	}
	backend := &attemptBackend{store: a.Store, in: in, gap: gap, base: base, files: files, evidence: map[string]curator.Evidence{}, snapshots: snapshots,
		procedure: a.ProcedureSource, withdrawn: map[string]bool{}}
	for _, path := range withdrawn {
		backend.withdrawn[path] = true
	}
	ids := make([]string, 0, len(t.evidence))
	for _, ev := range t.evidence {
		backend.evidence[ev.ID] = ev
		backend.order = append(backend.order, ev.ID)
		ids = append(ids, ev.ID)
	}
	ic := curator.InvestigationContext{AttemptID: in.AttemptID, WorkspaceID: in.WorkspaceID, BaseReleaseID: in.BaseReleaseID, GapID: in.GapID,
		PolicyVersion: in.PolicyVersion, AllowedSourceIDs: ids, ExperienceIDs: experience, FeedbackIDs: feedback, Budget: a.Budget}
	var ledger curator.Ledger = a.Store.CuratorLedger()
	if a.Ledger != nil {
		ledger = a.Ledger(a.Store)
	}
	registry := a.Registry
	if registry == nil && a.Procedures != nil && a.ProcedureSource != nil {
		registry = curator.ProcedureRegistry()
	}
	c := &curator.Curator{Backend: backend, Ledger: ledger, Provider: a.Provider, Policy: a.Policy, Extractors: slices.Clip(s.Rules),
		Registry: registry, Paths: a.Paths, Clock: a.Clock, Sleep: a.Sleep,
		DataAccess: &curator.DataAccessGate{Policy: s.DataAccess}}
	if a.ProcedureSource != nil {
		c.Procedures = a.Procedures
	}
	decision, err := c.Investigate(ctx, ic)
	if err != nil {
		return curator.ProposalDecision{}, fmt.Errorf("curator: %w", err)
	}
	return decision, nil
}
