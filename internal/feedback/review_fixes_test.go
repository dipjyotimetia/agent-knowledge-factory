package feedback_test

import (
	"context"
	"sort"
	"strconv"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
)

// A team scope the model names is never widened to the workspace. The row stays
// queued for a person and is not learnable.
func TestModelTeamScopeIsNotWidenedToWorkspace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.submit("agent-a", "kb://fixture/a", "Plain remark about how our payments team reads the doc.").ID
	model := &fakeModel{out: feedback.ModelOutput{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeTeam}}
	res, err := r.store.ClassifyPending(ctx, r.ws, model, on)
	if err != nil || res.Considered != 1 || res.Classified != 0 || res.Unknown != 1 {
		t.Fatalf("result = %+v %v", res, err)
	}
	rec := r.get(id)
	if rec.Class.Scope == feedback.ScopeWorkspace || rec.Class.Status != feedback.StatusNew || rec.Class.Learnable(r.clk.now()) {
		t.Fatalf("a team suggestion was widened: %+v", rec.Class)
	}
	if got := r.relevant([]string{"kb://fixture/a"}, nil); len(got) != 0 {
		t.Fatalf("a team suggestion was offered to the curator: %v", ids(got))
	}
}

type racingModel struct {
	fakeModel
	onCall func()
}

func (m *racingModel) Classify(ctx context.Context, in feedback.ModelInput) (feedback.ModelOutput, error) {
	out, err := m.fakeModel.Classify(ctx, in)
	m.onCall()
	return out, err
}

// A row that someone else classified while the model call was in flight is not
// counted as classified by this pass.
func TestModelCountersIgnoreRowsReclassifiedMeanwhile(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	id := r.submit("agent-a", "kb://fixture/a", "Plain remark about the doc.").ID
	model := &racingModel{fakeModel: fakeModel{out: feedback.ModelOutput{Kind: feedback.KindDomainCorrection, Scope: feedback.ScopeWorkspace}}}
	model.onCall = func() {
		if _, err := r.store.Dismiss(ctx, r.reviewer("rev-1"), id, "noise", ""); err != nil {
			t.Error(err)
		}
	}
	res, err := r.store.ClassifyPending(ctx, r.ws, model, on)
	if err != nil || res.Considered != 1 || res.Classified != 0 || res.Unknown != 0 {
		t.Fatalf("result = %+v %v", res, err)
	}
	if rec := r.get(id); rec.Class.Status != feedback.StatusDismissed {
		t.Fatalf("the dismissal was overwritten: %+v", rec.Class)
	}
}

// The cap on linked items applies to offered items. A cited item with a high
// ID is never dropped.
func TestLinkProposalKeepsCitedItemsBeyondTheCap(t *testing.T) {
	r := newRig(t)
	var offered []string
	for i := range 55 {
		offered = append(offered, r.submit("agent-a", "kb://fixture/a", durable+" Variant "+strconv.Itoa(i)+".").ID)
	}
	sort.Strings(offered)
	cited := offered[len(offered)-1]
	res := r.link(feedback.LinkInput{ProposalID: r.proposal(), Offered: offered, Cited: []string{cited}})
	if res.Cited != 1 {
		t.Fatalf("the cited item was dropped by the cap: %+v", res)
	}
	if res.Cited+res.Considered > 50 {
		t.Fatalf("more than the cap was linked: %+v", res)
	}
}

// A late link that changes which references an old correction maps to must not
// fail the page: the event is already ingested.
func TestIngestCorrectionsToleratesLateLinks(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	svc := experience.NewService(r.app, experienceConfig())
	svc.Clock = r.clk.now
	raw := `{"schema_version":1,"events":[` +
		`{"schema_version":1,"client_event_id":"u1","run_id":"run-1","event_type":"knowledge.used","occurred_at":"2026-11-29T09:58:00Z","sequence":0,` +
		`"knowledge_refs":[{"uri":"kb://fixture/a","release_sha":"abc12345"}]},` +
		`{"schema_version":1,"client_event_id":"c1","run_id":"run-1","event_type":"human.corrected","occurred_at":"2026-11-29T09:59:00Z","sequence":1,` +
		`"correction_text":` + jsonString(durable) + `}]}`
	if _, err := svc.IngestNative(ctx, r.agent("agent-a"), []byte(raw)); err != nil {
		t.Fatal(err)
	}
	pull := func() []experience.StoredEvent {
		all, err := experience.Store{DB: r.app}.ListEvents(ctx, r.ws, experience.Cursor{}, 100, experience.EventFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var out []experience.StoredEvent
		for _, ev := range all {
			if ev.Type == experience.TypeHumanCorrected {
				out = append(out, ev)
			}
		}
		return out
	}
	events := pull()
	if res, err := r.store.IngestCorrections(ctx, r.ws, events); err != nil || res.Created != 1 {
		t.Fatalf("first: %+v %v", res, err)
	}
	// A link observed after the correction does not change its mapping.
	later := `{"schema_version":1,"events":[{"schema_version":1,"client_event_id":"u2","run_id":"run-1","event_type":"knowledge.used","occurred_at":"2026-11-29T10:30:00Z","sequence":2,` +
		`"knowledge_refs":[{"uri":"kb://fixture/0","release_sha":"abc12345"}]}]}`
	if _, err := svc.IngestNative(ctx, r.agent("agent-a"), []byte(later)); err != nil {
		t.Fatal(err)
	}
	if res, err := r.store.IngestCorrections(ctx, r.ws, events); err != nil || res.Created != 0 || res.Duplicate != 1 {
		t.Fatalf("pinned replay: %+v %v", res, err)
	}
	// A link that arrives late but was observed before the correction sorts
	// ahead of the stored reference. The same key then carries other content.
	late := `{"schema_version":1,"events":[{"schema_version":1,"client_event_id":"u3","run_id":"run-1","event_type":"knowledge.used","occurred_at":"2026-11-29T09:57:00Z","sequence":3,` +
		`"knowledge_refs":[{"uri":"kb://fixture/0","release_sha":"abc12345"}]}]}`
	if _, err := svc.IngestNative(ctx, r.agent("agent-a"), []byte(late)); err != nil {
		t.Fatal(err)
	}
	res, err := r.store.IngestCorrections(ctx, r.ws, events)
	if err != nil {
		t.Fatalf("a conflicting key stalled the page: %v", err)
	}
	if res.Duplicate < 1 {
		t.Fatalf("late replay: %+v", res)
	}
}
