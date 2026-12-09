package skills

import (
	"strings"
	"testing"
)

func standard(body string) *Skill {
	return &Skill{Name: StandardWorkName, Description: "Rules every agent follows. Use when starting any task.", Body: body}
}

func TestValidateStandardWork(t *testing.T) {
	rules := func(n int) string {
		var b strings.Builder
		b.WriteString("# Standard work\n\n")
		for i := range n {
			b.WriteString("- Rule number ")
			b.WriteString(strings.Repeat("x", i%3+1))
			b.WriteString("\n")
		}
		return b.String()
	}
	if d := ValidateStandardWork(standard(rules(10))); len(d) != 0 {
		t.Fatalf("ten rules: %+v", d)
	}
	if d := ValidateStandardWork(standard("# Standard work\n\n1. Cite the source.\n2) Ask when unsure.\n")); len(d) != 0 {
		t.Fatalf("numbered rules: %+v", d)
	}
	cases := map[string]*Skill{
		"eleven rules":   standard(rules(11)),
		"eleven numbers": standard(strings.Repeat("1. rule\n", 11)),
		"too long":       standard("- " + strings.Repeat("a", StandardWorkMaxBytes)),
		"code block":     standard("- rule\n```sh\nrm -rf /\n```\n"),
		"tilde block":    standard("- rule\n~~~\nx\n~~~\n"),
		"secret":         standard("- use AKIAABCDEFGHIJKLMNOP for the bucket\n"),
		"script":         {Name: StandardWorkName, Body: "- rule\n", Scripts: []Script{{Path: "scripts/run.sh"}}},
		"asset":          {Name: StandardWorkName, Body: "- rule\n", Assets: []string{"assets/a.png"}},
		"reference":      {Name: StandardWorkName, Body: "- rule\n", References: []string{"references/r.md"}},
		"tool grant":     {Name: StandardWorkName, Body: "- rule\n", AllowedTools: "Bash"},
		"loader error":   {Name: StandardWorkName, Body: "- rule\n", Diagnostics: []Diagnostic{{Severity: SeverityError, Message: "bad name"}}},
	}
	for name, s := range cases {
		if d := ValidateStandardWork(s); len(d) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	if d := ValidateStandardWork(nil); len(d) != 1 {
		t.Errorf("nil skill: %+v", d)
	}
}

func TestIsStandardWork(t *testing.T) {
	if !IsStandardWork(standard("- r\n")) || IsStandardWork(&Skill{Name: "other"}) || IsStandardWork(nil) {
		t.Fatal("IsStandardWork")
	}
}
