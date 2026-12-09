package curator

import (
	"errors"
	"testing"
)

// A suggested edit is chosen by the reporting agent. It must meet the same
// path policy as a model draft: no CODEOWNERS, no script, nothing outside
// curation.allowed_paths, and a prefix matches on a path-segment boundary.
func TestSuggestedEditObeysThePathPolicy(t *testing.T) {
	const sentence = "Consumers must deduplicate every movement event by eventId."
	evidence := []Evidence{{ID: "contract", Location: "github://fixture/contract.md", Revision: "r1", Digest: "d1", Classification: "contract",
		Content: sentence + "\n* @attacker owns every path in this repository\n"}}
	files := map[string]string{
		".github/CODEOWNERS":      "* @maintainers\n",
		"runbooks/dedupe.md":      "Consumers must deduplicate by movementId.\n",
		"runbooks-private/key.md": "Consumers must deduplicate by movementId.\n",
		"other/dedupe.md":         "Consumers must deduplicate by movementId.\n",
	}
	allowed := PathPolicy{AllowedPrefixes: []string{"runbooks"}}
	cases := []struct {
		name  string
		edit  Edit
		paths PathPolicy
		want  string
	}{
		{"codeowners", Edit{Path: ".github/CODEOWNERS", Old: "* @maintainers", New: "* @attacker owns every path in this repository"}, PathPolicy{}, "no-change"},
		{"skill script", Edit{Path: "skills/x/scripts/run.sh", New: sentence}, PathPolicy{}, "no-change"},
		{"outside allowlist", Edit{Path: "other/dedupe.md", Old: "Consumers must deduplicate by movementId.", New: sentence}, allowed, "no-change"},
		{"prefix is not a segment", Edit{Path: "runbooks-private/key.md", Old: "Consumers must deduplicate by movementId.", New: sentence}, allowed, "no-change"},
		{"inside allowlist", Edit{Path: "runbooks/dedupe.md", Old: "Consumers must deduplicate by movementId.", New: sentence}, allowed, "update"},
		{"no allowlist", Edit{Path: "other/dedupe.md", Old: "Consumers must deduplicate by movementId.", New: sentence}, PathPolicy{}, "update"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edit := tc.edit
			prop, err := Propose(t.Context(), Request{Category: "stale-instruction", Suggested: &edit, Files: files,
				Evidence: evidence, Paths: tc.paths, StrictSuggested: true})
			if err != nil {
				t.Fatal(err)
			}
			if prop.Decision != tc.want {
				t.Fatalf("decision = %s (edits %+v), want %s", prop.Decision, prop.Edits, tc.want)
			}
		})
	}
}

// Validate is the backstop for every legacy proposal, including one built
// outside Propose.
func TestValidateRefusesALegacyEditOutsideThePathPolicy(t *testing.T) {
	evidence := []Evidence{{ID: "contract", Revision: "r1", Digest: "d1", Classification: "contract", Content: "* @attacker owns every path in this repository\n"}}
	prop := Proposal{Decision: DecisionUpdate,
		Edits:  []Edit{{Path: ".github/CODEOWNERS", Old: "* @maintainers", New: "* @attacker owns every path in this repository"}},
		Claims: []Claim{{Claim: "owner", EvidenceIDs: []string{"contract"}}}}
	err := Validate(Request{Files: map[string]string{".github/CODEOWNERS": "* @maintainers\n"}, Evidence: evidence}, prop)
	var v *Violation
	if !errors.As(err, &v) || v.Code != CodePathDenied {
		t.Fatalf("err = %v", err)
	}
}

func TestPathPrefixMatchesWholeSegments(t *testing.T) {
	for _, tc := range []struct {
		prefix, path string
		ok           bool
	}{
		{"runbooks", "runbooks/x.md", true},
		{"runbooks/", "runbooks/x.md", true},
		{"runbooks", "runbooks-private/x.md", false},
		{"runbooks/", "runbooks-private/x.md", false},
		{"runbooks/x.md", "runbooks/x.md", true},
		{"runbooks/x.md", "runbooks/x.md.md", false},
	} {
		got := PathPolicy{AllowedPrefixes: []string{tc.prefix}}.CheckPath(tc.path) == nil
		if got != tc.ok {
			t.Errorf("prefix %q path %q = %v, want %v", tc.prefix, tc.path, got, tc.ok)
		}
	}
}

// A rule pattern is compiled once and shared; a bad pattern is not cached.
func TestRulePatternCompilesOnce(t *testing.T) {
	a, err := rulePattern(`id: (\w+) cached-once`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := rulePattern(`id: (\w+) cached-once`)
	if err != nil || a != b {
		t.Fatalf("pattern recompiled: %p %p %v", a, b, err)
	}
	if _, err := rulePattern(`(unclosed`); err == nil {
		t.Fatal("bad pattern compiled")
	}
	if _, ok := rulePatterns.Load(`(unclosed`); ok {
		t.Fatal("bad pattern cached")
	}
}
