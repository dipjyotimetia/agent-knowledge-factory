package index

import (
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

func TestRetiredSkillLeavesTheApprovedSet(t *testing.T) {
	bundle := &okf.Bundle{Root: "/knowledge", URIPrefix: "kb://bundle"}
	live := &skills.Skill{Dir: "/knowledge/skills/payment-retry", Name: "payment-retry", Description: "retry", Body: "steps"}
	retired := &skills.Skill{Dir: "/knowledge/skills/old-retry", Name: "old-retry", Description: "retired", Body: "tombstone",
		Metadata: map[string]string{"x-akf-status": "retired", "x-akf-retire-reason": "stale"}}
	docs := documents(bundle, []*skills.Skill{live, retired}, time.Unix(0, 0).UTC(), dataaccess.Policy{}, lifecycle.Policy{})
	if len(docs) != 2 {
		t.Fatalf("docs = %d", len(docs))
	}
	if !docs[0].Approved || docs[0].Status != "stable" {
		t.Fatalf("live skill = %+v", docs[0])
	}
	if docs[1].Approved || docs[1].Status != "deprecated" {
		t.Fatalf("retired skill = %+v", docs[1])
	}
}
