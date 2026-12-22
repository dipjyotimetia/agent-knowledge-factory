package workflows

import (
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
)

// Each activity call gets its own attempt over the shared steps. What one
// attempt sets or appends never reaches another attempt or the configured
// steps, even when a configured slice has spare capacity.
func TestAttemptStateIsNotShared(t *testing.T) {
	static := make([]curator.Evidence, 1, 4)
	static[0] = curator.Evidence{ID: "static"}
	a := &InvestigationActivities{Agentic: &Agentic{}, Steps: Steps{Evidence: static}}
	first := a.attempt(investigation.Input{AttemptID: "a1"})
	second := a.attempt(investigation.Input{AttemptID: "a2"})
	if first.steps != &a.Steps || second.steps != &a.Steps {
		t.Fatal("attempts do not share the configured steps")
	}
	if first == second || first.agentic == second.agentic || first.agentic == a.Agentic {
		t.Fatal("attempts share per-attempt state")
	}
	if first.in.AttemptID != "a1" || second.in.AttemptID != "a2" {
		t.Fatalf("attempt inputs %q %q", first.in.AttemptID, second.in.AttemptID)
	}

	load := a.evidenceLoader()
	var err error
	if first.evidence, _, err = load(t.Context(), investigation.Input{}, nil); err != nil {
		t.Fatal(err)
	}
	if second.evidence, _, err = load(t.Context(), investigation.Input{}, nil); err != nil {
		t.Fatal(err)
	}
	first.evidence = append(first.evidence, curator.Evidence{ID: "first"})
	second.evidence = append(second.evidence, curator.Evidence{ID: "second"})
	if first.evidence[1].ID != "first" || second.evidence[1].ID != "second" {
		t.Fatalf("an append in one attempt reached another: %q %q", first.evidence[1].ID, second.evidence[1].ID)
	}
	if len(a.Steps.Evidence) != 1 || static[:2][1].ID != "" {
		t.Fatal("an attempt's append wrote into the configured evidence")
	}

	first.offered = append(first.offered, "feedback-1")
	first.cited = append(first.cited, "feedback-1")
	if len(second.offered) != 0 || len(second.cited) != 0 {
		t.Fatal("feedback offered to one attempt reached another")
	}
}
