package curator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

// The fixture is a warehouse domain. It shares no text, path or rule with the
// banking demo, so a passing test cannot depend on banking behaviour.
const (
	labelDoc = "---\ntype: Reference\ntitle: Pallet labelling\nstatus: stable\n---\n\n# Pallet labelling\n\n" +
		"Warehouse staff must print the pallet label using the `label_code` field.\n\nLabels are reprinted on request.\n"
	policyDoc = "# Labelling policy\n\nWarehouse staff must print the pallet label using the `sscc_code` field.\nReprints require a supervisor.\n"
	oldSent   = "Warehouse staff must print the pallet label using the `label_code` field."
	newSent   = "Warehouse staff must print the pallet label using the `sscc_code` field."
	policyRev = "1111111111111111111111111111111111111111"
)

type rig struct {
	t        *testing.T
	backend  *fakeBackend
	ledger   *curator.MemoryLedger
	provider *scripted
	ic       curator.InvestigationContext
	cur      *curator.Curator
	clock    *fakeClock
}

type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

type fakeBackend struct {
	mu            sync.Mutex
	gap           curator.GapView
	base          curator.BaseView
	evidence      map[string]curator.Evidence
	order         []string
	experience    map[string]curator.ExperienceView
	feedback      map[string]curator.FeedbackView
	evidenceReads int
	// missing lists allowed sources whose snapshot cannot be found.
	missing map[string]bool
}

func (b *fakeBackend) Gap(context.Context, curator.InvestigationContext) (curator.GapView, error) {
	return b.gap, nil
}

func (b *fakeBackend) Base(context.Context, curator.InvestigationContext) (curator.BaseView, error) {
	return b.base, nil
}

func (b *fakeBackend) Sources(context.Context, curator.InvestigationContext) ([]curator.SourceDescriptor, error) {
	var out []curator.SourceDescriptor
	for _, id := range b.order {
		ev := b.evidence[id]
		out = append(out, curator.SourceDescriptor{ID: ev.ID, SnapshotID: "snap-" + ev.ID, Location: ev.Location, Revision: ev.Revision, Digest: ev.Digest,
			Classification: ev.Classification, Trust: curator.Trust(ev.Classification), Scope: "workspace", Bytes: len(ev.Content), ContentAvailable: curator.Authoritative(ev)})
	}
	return out, nil
}

func (b *fakeBackend) Evidence(_ context.Context, ic curator.InvestigationContext, id string) (curator.Evidence, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.evidenceReads++
	if b.missing[id] {
		return curator.Evidence{}, curator.ErrNotFound
	}
	if slices.Contains(ic.AllowedSourceIDs, id) {
		return b.evidence[id], nil
	}
	return curator.Evidence{}, curator.ErrDenied
}

func (b *fakeBackend) Experience(_ context.Context, _ curator.InvestigationContext, id string) (curator.ExperienceView, error) {
	if v, ok := b.experience[id]; ok {
		return v, nil
	}
	return curator.ExperienceView{}, curator.ErrNotFound
}

func (b *fakeBackend) Feedback(_ context.Context, _ curator.InvestigationContext, id string) (curator.FeedbackView, error) {
	if v, ok := b.feedback[id]; ok {
		return v, nil
	}
	return curator.FeedbackView{}, curator.ErrNotFound
}

func policyEvidence(id, class, content string) curator.Evidence {
	return curator.Evidence{ID: id, Location: "github://acme/ops/policies/" + id + ".md", Revision: policyRev, Digest: curator.DigestOf(content),
		Classification: class, Content: content}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	files := map[string]string{
		"index.md":                     "---\nokf_version: \"0.3\"\ntitle: Ops\nx-akf-uri-prefix: kb://ops\n---\n\n# Ops\n",
		"runbooks/pallet-labelling.md": labelDoc,
		"runbooks/dock-safety.md":      "---\ntype: Reference\ntitle: Dock safety\nstatus: stable\n---\n\n# Dock safety\n\nWear a vest on the dock.\n",
	}
	ev := policyEvidence("labelling-policy", "policy", policyDoc)
	b := &fakeBackend{
		gap: curator.GapView{ID: "g1", Category: "stale-instruction", Summary: "Pallet label guide names the wrong field",
			Observed: "Printed labels fail scanning at the dock", Expected: "The labelling policy uses sscc_code", KnowledgeRefs: []string{"kb://ops/runbooks/pallet-labelling"}},
		base:       curator.BaseView{SHA: "base-sha-1", TreeDigest: "tree-digest-1", Files: files},
		evidence:   map[string]curator.Evidence{ev.ID: ev},
		order:      []string{ev.ID},
		experience: map[string]curator.ExperienceView{"exp-1": {ID: "exp-1", EventType: "tool.completed", Outcome: "failure", ErrorCode: "scan_failed"}},
		feedback:   map[string]curator.FeedbackView{"fb-1": {ID: "fb-1", KnowledgeURI: "kb://ops/runbooks/pallet-labelling", Revision: "base-sha-1", Observation: "labels do not scan"}},
	}
	clock := &fakeClock{at: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	r := &rig{t: t, backend: b, ledger: curator.NewMemoryLedger(), provider: &scripted{name: "fake-model"}, clock: clock}
	r.ic = curator.InvestigationContext{AttemptID: "a1", WorkspaceID: "ws-a", BaseReleaseID: "rel-1", GapID: "g1", PolicyVersion: "p1",
		AllowedSourceIDs: []string{ev.ID}, ExperienceIDs: []string{"exp-1"}, FeedbackIDs: []string{"fb-1"}}
	r.cur = &curator.Curator{Backend: b, Ledger: r.ledger, Provider: r.provider, Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true},
		Clock: clock.Now, Sleep: func(context.Context, time.Duration) error { return nil }}
	return r
}

func (r *rig) run() (curator.ProposalDecision, error) {
	r.t.Helper()
	return r.cur.Investigate(context.Background(), r.ic)
}

// act renders one provider reply.
func act(name string, args any) string {
	raw, err := json.Marshal(map[string]any{"action": name, "args": args})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

type step struct {
	text         string
	in, out      int
	err          error
	beforeReturn func()
}

func reply(text string) step { return step{text: text, in: 400, out: 80} }

// scripted is a deterministic provider. It records every request.
type scripted struct {
	mu    sync.Mutex
	name  string
	steps []step
	calls int
	reqs  []curator.CompletionRequest
	// dynamic, when set, chooses the reply instead of the script.
	dynamic func(call int, req curator.CompletionRequest) step
}

func (p *scripted) Name() string { return p.name }

func (p *scripted) Complete(ctx context.Context, req curator.CompletionRequest) (curator.CompletionResponse, error) {
	p.mu.Lock()
	i := p.calls
	p.calls++
	p.reqs = append(p.reqs, req)
	var s step
	switch {
	case p.dynamic != nil:
		s = p.dynamic(i, req)
	case i < len(p.steps):
		s = p.steps[i]
	default:
		p.mu.Unlock()
		return curator.CompletionResponse{}, errors.New("script exhausted")
	}
	p.mu.Unlock()
	if s.beforeReturn != nil {
		s.beforeReturn()
	}
	if err := ctx.Err(); err != nil {
		return curator.CompletionResponse{}, err
	}
	if s.err != nil {
		return curator.CompletionResponse{}, s.err
	}
	return curator.CompletionResponse{Text: s.text, InputTokens: s.in, OutputTokens: s.out}, nil
}

func (p *scripted) prompts() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var b strings.Builder
	for _, r := range p.reqs {
		b.WriteString(r.System)
		b.WriteString(r.User)
	}
	return b.String()
}

func (p *scripted) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type statusErr int

func (e statusErr) Error() string       { return fmt.Sprintf("status %d", int(e)) }
func (e statusErr) ProviderStatus() int { return int(e) }

// validDraft is a grounded replace of the stale sentence.
func validDraft() map[string]any {
	return map[string]any{
		"decision": "update", "base_sha": "base-sha-1", "base_tree_digest": "tree-digest-1",
		"operations": []any{map[string]any{"op": "replace", "path": "runbooks/pallet-labelling.md", "old_digest": curator.DigestOf(labelDoc),
			"hunks": []any{map[string]any{"old": oldSent, "new": newSent}}, "claim_ids": []string{"c1"}}},
		"claims": []any{map[string]any{"id": "c1", "subject": "pallet label", "predicate": "is printed using", "value": "sscc_code", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": "labelling-policy", "digest": curator.DigestOf(policyDoc), "quote": newSent}}}},
		"rationale": "The policy names sscc_code.", "uncertainty": "none", "risk": "low",
		"evaluation_intent": map[string]any{"queries": []string{"pallet label field"}},
	}
}

func clone(m map[string]any) map[string]any {
	raw, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func mustActionable(t *testing.T, d curator.ProposalDecision) {
	t.Helper()
	if !d.Actionable() || len(d.Edits) == 0 || len(d.Claims) == 0 {
		t.Fatalf("decision is not an edit: %+v", d)
	}
}

func mustAbstain(t *testing.T, d curator.ProposalDecision, reason string) {
	t.Helper()
	if d.Actionable() || len(d.Edits) != 0 || len(d.Claims) != 0 {
		t.Fatalf("an abstention carried edits: %+v", d)
	}
	if d.AbstainReason != reason {
		t.Fatalf("abstain reason = %q (%s), want %q", d.AbstainReason, d.ReasonDetail, reason)
	}
}
