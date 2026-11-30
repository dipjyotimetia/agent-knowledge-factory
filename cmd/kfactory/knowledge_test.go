package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runKnowledge(t *testing.T, config string, args ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	root := newRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"knowledge"}, append(args, "--config", path)...))
	err := root.Execute()
	return out.String(), err
}

// 33-D: withdrawal is an operator action. Without the operator identity and the
// operator database role the command refuses before it touches the database,
// and the commands that only list need a database too.
func Test33DKnowledgeCommandsNeedTheirAuthority(t *testing.T) {
	cfg := "workspace: {workspace_id: demo}\n"
	if _, err := runKnowledge(t, cfg, "withdraw", "--uri", "kb://demo/x", "--reason", "incident", "--yes"); err == nil || !strings.Contains(err.Error(), "operator.actor_id") {
		t.Fatalf("withdraw without the operator identity: %v", err)
	}
	if _, err := runKnowledge(t, cfg, "conflicts", "acknowledge", "00000000-0000-0000-0000-000000000000", "--yes"); err == nil || !strings.Contains(err.Error(), "operator.actor_id") {
		t.Fatalf("acknowledge without the operator identity: %v", err)
	}
	if _, err := runKnowledge(t, cfg, "lifecycle"); err == nil || !strings.Contains(err.Error(), "database connection") {
		t.Fatalf("list without a database: %v", err)
	}
	// A reason is required and there is no flag that clears a withdrawal.
	if _, err := runKnowledge(t, cfg, "withdraw", "--uri", "kb://demo/x"); err == nil {
		t.Fatal("withdraw without a reason")
	}
	if out, err := runKnowledge(t, cfg, "withdraw", "--help"); err != nil || strings.Contains(out, "--lift") || strings.Contains(out, "--reinstate") {
		t.Fatalf("a manual lift exists: %s %v", out, err)
	}
}

// 33-E: kfactory validate reports lifecycle findings by code and never echoes a
// value, and a valid tree with lifecycle fields passes.
func Test33EValidateReportsLifecycleFindings(t *testing.T) {
	doc := func(extra string) string {
		return "---\ntype: Note\ntitle: T\nstatus: stable\n" + extra + "---\n\nBody.\n"
	}
	out, err := validateTree(t, map[string]string{
		"a.md": doc("x-akf-supersedes: [b]\n"), "b.md": doc("x-akf-supersedes: [a]\n"), "c.md": doc("x-akf-valid-until: tomorrow-ish\n"),
	})
	if err == nil || !strings.Contains(out, "supersedes-cycle") || !strings.Contains(out, "invalid-valid-until") || strings.Contains(out, "tomorrow-ish") {
		t.Fatalf("%s %v", out, err)
	}
	if out, err := validateTree(t, map[string]string{"a.md": doc("x-akf-owner: team\nx-akf-review-due: 2027-01-01\n"), "b.md": doc("")}); err != nil {
		t.Fatalf("%s %v", out, err)
	}
}
