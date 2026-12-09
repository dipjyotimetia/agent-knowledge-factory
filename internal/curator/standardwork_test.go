package curator

import "testing"

// ADR 0025: any proposal that touches the standard work skill is high risk,
// whatever the curator or model said, including a retire.
func TestScreenForcesStandardWorkToHighRisk(t *testing.T) {
	body := "---\nname: standard-work\ndescription: Rules. Use when starting a task.\n---\n\n# Standard work\n\n- Cite the release you used.\n"
	cases := []Proposal{
		{Decision: DecisionUpdate, Risk: "low", Edits: []Edit{{Path: "skills/standard-work/SKILL.md", New: body}}},
		{Decision: DecisionCreateSkill, Risk: "medium", Edits: []Edit{{Path: "./skills/standard-work/SKILL.md", New: body}}},
		{Decision: DecisionRetire, Risk: "medium", TargetPaths: []string{"skills/standard-work/SKILL.md"}},
	}
	for _, p := range cases {
		if got := Screen(map[string]string{}, p, 0); got.Risk != "high" {
			t.Errorf("%s on standard work: risk %q, want high", p.Decision, got.Risk)
		}
	}
	other := Proposal{Decision: DecisionUpdate, Risk: "low", Edits: []Edit{{Path: "skills/standard-workflow/SKILL.md", New: body}}}
	if got := Screen(map[string]string{}, other, 0); got.Risk != "low" {
		t.Errorf("a different skill became %q", got.Risk)
	}
}
