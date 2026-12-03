package workflows

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

type fakeProcedures struct{ procedureGap bool }

func (f fakeProcedures) ViewForGap(context.Context, string) (curator.ProcedureView, bool, error) {
	return curator.ProcedureView{}, f.procedureGap, nil
}

func (f fakeProcedures) IsProcedureGap(context.Context, string) (bool, error) {
	return f.procedureGap, nil
}

const bareSkill = "---\nname: bare-skill\ndescription: A short skill.\n---\n\n# Bare\n\n1. Do the thing.\n"

func writeSkill(t *testing.T, body string) (root string, loaded []*skills.Skill) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(root, "skills", "bare-skill")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := skills.LoadTree(root)
	if err != nil || len(loaded) != 1 || !loaded[0].Valid() {
		t.Fatalf("load: %v %+v", err, loaded)
	}
	return root, loaded
}

// 30-D and 30-E: the KF-22 gate applies the mined-skill rules to a skill a
// procedure gap creates, and to any skill that declares itself mined. A skill
// of an ordinary gap is judged by the ordinary loader as before. A hand-written
// skill that a procedure gap only extends keeps the structure it had.
func Test30DGateAppliesTheMinedSkillRulesToProcedureGaps(t *testing.T) {
	root, loaded := writeSkill(t, bareSkill)
	create := Prepared{GapID: "g1", Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", New: bareSkill}}}}
	extend := Prepared{GapID: "g1", Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", Old: "# Bare", New: "# Bare skill"}}}}
	cases := []struct {
		name     string
		steps    Steps
		prepared Prepared
		fails    bool
	}{
		{"procedure gap creating a bare skill", Steps{Procedures: fakeProcedures{true}}, create, true},
		{"procedure gap extending an existing skill", Steps{Procedures: fakeProcedures{true}}, extend, false},
		{"ordinary gap creating a bare skill", Steps{Procedures: fakeProcedures{false}}, create, false},
		{"no procedure store configured", Steps{}, create, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.steps.vetProcedureSkills(context.Background(), c.prepared, loaded, root)
			if (err != nil) != c.fails {
				t.Fatalf("err = %v, fails = %v", err, c.fails)
			}
			if err != nil && !strings.Contains(err.Error(), "is not valid") {
				t.Fatalf("the failure does not name the skill: %v", err)
			}
		})
	}
	// A skill that declares itself mined is held to the rules wherever it comes from.
	tagged := strings.Replace(bareSkill, "description: A short skill.", "description: A short skill.\ntags: [procedure-mining]", 1)
	root, loaded = writeSkill(t, tagged)
	if err := (&Steps{}).vetProcedureSkills(context.Background(), Prepared{GapID: "g2"}, loaded, root); err == nil {
		t.Fatal("a mined skill that breaks the rules passed the gate")
	}
}

// A procedure review shows the support, scope and counterexamples from the
// stored decision, and nothing for any other proposal.
func Test30EReviewBodyCarriesTheProcedureNoteOnlyForMinedSkills(t *testing.T) {
	prop := curator.Proposal{Claims: []curator.Claim{{Claim: "Step 1 uses `run_tests`.", EvidenceIDs: []string{"policy-1"}}}}
	plain := prBodyWith(prop, "diff", "")
	if strings.Contains(plain, "Procedure review") {
		t.Fatalf("an ordinary proposal carries a procedure note: %s", plain)
	}
	with := prBodyWith(prop, "diff", "Procedure review. support 3.\n\n"+procedureReviewText+"\n\n")
	for _, want := range []string{"A human must merge this", "Procedure review", "not machine-verified", "do not show that the steps cause the result", "nothing here has been executed"} {
		if !strings.Contains(with, want) {
			t.Errorf("review body lacks %q", want)
		}
	}
}

// 30-D on the V2 path: Prepare rebuilds the proposed skill directories from the
// proposal and the base tree, so a procedure gap that creates a bare skill, or
// any proposal that leaves a mined-tagged skill broken, is refused before a
// proposal is stored. An ordinary skill edit passes.
func Test30DPrepareVetsTheProposedSkillTree(t *testing.T) {
	tagged := strings.Replace(bareSkill, "description: A short skill.", "description: A short skill.\ntags: [procedure-mining]", 1)
	cases := []struct {
		name     string
		steps    Steps
		prepared Prepared
		fails    bool
	}{
		{"procedure gap creating a bare skill", Steps{Procedures: fakeProcedures{true}},
			Prepared{GapID: "g1", Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", New: bareSkill}}}}, true},
		{"ordinary gap creating a bare skill", Steps{Procedures: fakeProcedures{false}},
			Prepared{GapID: "g1", Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", New: bareSkill}}}}, false},
		{"edit that leaves a mined skill broken", Steps{},
			Prepared{GapID: "g2", Files: map[string]string{"skills/bare-skill/SKILL.md": tagged},
				Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", Old: "# Bare", New: "# Bare skill"}}}}, true},
		{"edit outside skills", Steps{Procedures: fakeProcedures{true}},
			Prepared{GapID: "g3", Files: map[string]string{"docs/a.md": "x"},
				Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "docs/a.md", Old: "x", New: "y"}}}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.steps.vetProposedSkills(context.Background(), c.prepared)
			if (err != nil) != c.fails {
				t.Fatalf("err = %v, fails = %v", err, c.fails)
			}
		})
	}
}

type failingProcedures struct{ fakeProcedures }

func (failingProcedures) IsProcedureGap(context.Context, string) (bool, error) {
	return false, errors.New("statement timeout")
}

// A database error while vetting is not a verdict on the proposal: it must be
// returned for the activity to retry, never turned into insufficient evidence.
func Test30DPrepareVetRetriesATransientError(t *testing.T) {
	prepared := Prepared{GapID: "g1", Proposal: curator.Proposal{Edits: []curator.Edit{{Path: "skills/bare-skill/SKILL.md", New: bareSkill}}}}
	err := (&Steps{Procedures: failingProcedures{}}).vetProposedSkills(context.Background(), prepared)
	if err == nil || errors.Is(err, errInvalidProcedureSkill) {
		t.Fatalf("a transient error was classified as an invalid skill: %v", err)
	}
	err = (&Steps{Procedures: fakeProcedures{true}}).vetProposedSkills(context.Background(), prepared)
	if !errors.Is(err, errInvalidProcedureSkill) {
		t.Fatalf("an invalid mined skill was not classified: %v", err)
	}
}
