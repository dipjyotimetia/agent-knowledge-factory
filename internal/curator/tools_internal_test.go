package curator

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// toolsBackend answers every scoped read with a fixed, allowed record.
type toolsBackend struct{}

func (toolsBackend) Gap(context.Context, InvestigationContext) (GapView, error) {
	return GapView{}, nil
}

func (toolsBackend) Base(context.Context, InvestigationContext) (BaseView, error) {
	return BaseView{}, nil
}

func (toolsBackend) Sources(context.Context, InvestigationContext) ([]SourceDescriptor, error) {
	return nil, nil
}

func (toolsBackend) Evidence(_ context.Context, _ InvestigationContext, id string) (Evidence, error) {
	return Evidence{ID: id, Classification: "contract", Content: "The dock opens at six."}, nil
}

func (toolsBackend) Experience(_ context.Context, _ InvestigationContext, id string) (ExperienceView, error) {
	return ExperienceView{ID: id}, nil
}

func (toolsBackend) Feedback(_ context.Context, _ InvestigationContext, id string) (FeedbackView, error) {
	return FeedbackView{ID: id}, nil
}

// Every registered tool is built by Registry.Add, so the value its decoder
// produces is the value its runner takes. This drives each tool of the
// largest registry through bind and run with valid arguments: none may panic
// or report a type mismatch, terminal tools must decode to the type the loop
// reads, and strict decoding must still reject unknown fields and trailing data.
func TestEveryRegisteredToolDecodesWhatItRuns(t *testing.T) {
	valid := map[string]string{
		ToolSearchKnowledge: `{"query":"dock","type":"concept","limit":2}`,
		ToolReadKnowledge:   `{"uri":"kb://bundle/ops/dock","offset":0,"length":10}`,
		ToolListSources:     `{"scope":"workspace"}`,
		ToolReadEvidence:    `{"id":"src-1","offset":0,"length":8}`,
		ToolReadExperience:  `{"id":"exp-1"}`,
		ToolReadFeedback:    `{"id":"fb-1"}`,
		ToolReadProcedure:   `{}`,
		ToolProposePatch:    `{}`,
		ToolAbstain:         `{"reason":"no-change-needed"}`,
	}
	ic := InvestigationContext{BaseReleaseID: "rel-1", AllowedSourceIDs: []string{"src-1"},
		ExperienceIDs: []string{"exp-1"}, FeedbackIDs: []string{"fb-1"}}
	base := BaseView{SHA: "base-sha", Files: map[string]string{"ops/dock.md": "---\ntitle: Dock\n---\nThe dock opens at six.\n"}}
	sess := newSession(ic, toolsBackend{}, GapView{}, base, []SourceDescriptor{{ID: "src-1", Location: "github://example/dock.md"}})

	reg := ProcedureRegistry()
	for _, name := range reg.Names() {
		tool, _ := reg.Lookup(name)
		raw, ok := valid[name]
		if !ok {
			t.Errorf("tool %s has no valid example in this test; add one", name)
			continue
		}
		c, err := tool.bind(json.RawMessage(raw))
		if err != nil {
			t.Errorf("tool %s rejected valid arguments: %v", name, err)
			continue
		}
		switch name {
		case ToolAbstain:
			if _, ok := c.args.(abstainArgs); !ok || c.run != nil {
				t.Errorf("tool %s decoded to %T, runner set %v", name, c.args, c.run != nil)
			}
		case ToolProposePatch:
			if _, ok := c.args.(Draft); !ok || c.run != nil {
				t.Errorf("tool %s decoded to %T, runner set %v", name, c.args, c.run != nil)
			}
		default:
			if tool.Terminal || c.run == nil {
				t.Errorf("tool %s has no runner", name)
				continue
			}
			res, err := c.run(t.Context(), sess)
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Errorf("tool %s failed on valid arguments: %v", name, err)
			}
			if err == nil && res.Body == nil {
				t.Errorf("tool %s returned no body", name)
			}
		}
		for _, bad := range []string{`{"unexpected":1}`, raw + ` {}`} {
			if _, err := tool.bind(json.RawMessage(bad)); !errors.Is(err, ErrInvalidArgs) {
				t.Errorf("tool %s accepted %s: %v", name, bad, err)
			}
		}
		if _, err := tool.bind(nil); err != nil {
			t.Errorf("tool %s rejected empty arguments: %v", name, err)
		}
	}
}
