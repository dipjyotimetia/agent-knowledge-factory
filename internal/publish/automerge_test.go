package publish

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
)

func TestAdmitRefusesUnconfirmedRiskyBlockedAndNonNoteChanges(t *testing.T) {
	policy := AutoMergePolicy{Enabled: true, MaxFiles: 5, MaxBytes: 1024}
	note := map[string]string{"events/note.md": "The limit is 10.\n"}
	base := AutoMergeRequest{Policy: policy, Decision: curator.DecisionUpdate, EvalPassed: true, EvidencePinned: true, Risk: "low", Blocked: func(string) bool { return false }}
	if reason, ok := admit(base, note, 20); !ok {
		t.Fatalf("baseline refused: %s", reason)
	}
	for name, mutate := range map[string]func(*AutoMergeRequest){
		"acknowledge":      func(r *AutoMergeRequest) { r.NeedsConfirmation = true },
		"risk":             func(r *AutoMergeRequest) { r.Risk = "medium" },
		"risk-empty":       func(r *AutoMergeRequest) { r.Risk = "" },
		"withdrawn":        func(r *AutoMergeRequest) { r.Blocked = func(p string) bool { return p == "events/note.md" } },
		"withdrawal-check": func(r *AutoMergeRequest) { r.Blocked = nil },
	} {
		req := base
		mutate(&req)
		if reason, ok := admit(req, note, 20); ok || reason == "" {
			t.Fatalf("%s was admitted", name)
		}
	}
	for _, p := range []string{".github/CODEOWNERS", ".github/workflows/ci.yml", "CODEOWNERS", "Makefile", "Dockerfile", "main.go", "web/app.ts"} {
		if reason, ok := admit(base, map[string]string{p: "x\n"}, 2); ok || reason != "skill-signoff" {
			t.Fatalf("%s = %s %v", p, reason, ok)
		}
	}
}

func TestAdmitRefusesSkillsAndOpenGates(t *testing.T) {
	policy := AutoMergePolicy{Enabled: true, MaxFiles: 5, MaxBytes: 1024}
	note := map[string]string{"events/note.md": "The limit is 10.\n"}
	req := AutoMergeRequest{Policy: policy, Decision: curator.DecisionUpdate, EvalPassed: true, EvidencePinned: true, Risk: "low", Blocked: func(string) bool { return false }}
	if reason, ok := admit(req, note, len(note["events/note.md"])); !ok || reason != "" {
		t.Fatalf("note = %s %v", reason, ok)
	}
	skill := map[string]string{"skills/payment-retry/SKILL.md": "---\nname: payment-retry\n---\n"}
	if reason, ok := admit(req, skill, 20); ok || reason != "skill-signoff" {
		t.Fatalf("skill = %s %v", reason, ok)
	}
	script := map[string]string{"events/note.md": "#!/bin/sh\necho hi\n"}
	if reason, ok := admit(req, script, 20); ok || reason != "skill-signoff" {
		t.Fatalf("script = %s %v", reason, ok)
	}
	req.Decision = curator.DecisionCreateSkill
	if reason, ok := admit(req, note, 10); ok || reason != "decision" {
		t.Fatalf("create-skill = %s %v", reason, ok)
	}
	req.Decision = curator.DecisionRetire
	req.EvalPassed = false
	if reason, ok := admit(req, note, 10); ok || reason != "eval" {
		t.Fatalf("eval = %s %v", reason, ok)
	}
	req.EvalPassed = true
	req.EvidencePinned = false
	if reason, ok := admit(req, note, 10); ok || reason != "evidence" {
		t.Fatalf("evidence = %s %v", reason, ok)
	}
	req.EvidencePinned = true
	req.Contradictions = 1
	if reason, ok := admit(req, note, 10); ok || reason != "contradiction" {
		t.Fatalf("contradiction = %s %v", reason, ok)
	}
	req.Contradictions = 0
	secret := map[string]string{"events/note.md": "token ghp_abcdefghijklmnopqrstuvwxyz"}
	if reason, ok := admit(req, secret, 40); ok || reason != "secret" {
		t.Fatalf("secret = %s %v", reason, ok)
	}
	req.Policy.MaxFiles = 1
	wide := map[string]string{"events/a.md": "a", "events/b.md": "b"}
	if reason, ok := admit(req, wide, 2); ok || reason != "blast-radius" {
		t.Fatalf("blast = %s %v", reason, ok)
	}
}

func TestCodeOwnerPatterns(t *testing.T) {
	rules := parseCodeOwners("# humans only\n/skills/ @humans\n**/scripts/** @humans\n")
	if owners := winningOwners(rules, "skills/example/SKILL.md"); len(owners) != 1 || owners[0] != "@humans" {
		t.Fatalf("skill owners = %v", owners)
	}
	if owners := winningOwners(rules, "skills/example/scripts/run.sh"); len(owners) != 1 {
		t.Fatalf("script owners = %v", owners)
	}
	if owners := winningOwners(rules, "events/note.md"); len(owners) != 0 {
		t.Fatalf("note owners = %v", owners)
	}
	blanket := parseCodeOwners("* @humans\n")
	if owners := winningOwners(blanket, "events/note.md"); len(owners) != 1 {
		t.Fatal("blanket did not match a note")
	}
}

func TestRequestNonSkillAutoMergeGates(t *testing.T) {
	sha := strings.Repeat("a", 40)
	note := "The limit is 10.\n"
	var sawGraph string
	var armed any
	listed := []map[string]string{{"filename": "events/note.md", "status": "modified"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/7") && r.Method == http.MethodGet:
			write(map[string]any{"node_id": "PR_kwDO1234", "auto_merge": armed, "head": map[string]string{"sha": sha}})
		case strings.Contains(r.URL.Path, "/pulls/7/files"):
			write(listed)
		case strings.Contains(r.URL.Path, "/contents/events/note.md"):
			write(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(note))})
		case strings.Contains(r.URL.Path, "/check-runs"):
			write(map[string]any{"total_count": 1, "check_runs": []map[string]string{{"status": "completed", "conclusion": "success"}}})
		case strings.Contains(r.URL.Path, "/rules/branches/main"):
			write([]map[string]any{
				{"type": "pull_request", "ruleset_id": 7, "parameters": map[string]any{"required_approving_review_count": 0, "require_code_owner_review": true}},
				{"type": "non_fast_forward", "ruleset_id": 7},
				{"type": "required_status_checks", "ruleset_id": 7, "parameters": map[string]any{"required_status_checks": []map[string]string{{"context": "test"}}}},
			})
		case strings.HasSuffix(r.URL.Path, "/rulesets/7"):
			write(map[string]string{"current_user_can_bypass": "never"})
		case strings.Contains(r.URL.Path, "/contents/CODEOWNERS"):
			text := "/skills/ @humans\n**/scripts/** @humans\n"
			write(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(text))})
		case r.URL.Path == "/graphql":
			raw, _ := io.ReadAll(r.Body)
			sawGraph = string(raw)
			write(map[string]any{"data": map[string]any{"enablePullRequestAutoMerge": map[string]any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	gh := &GitHub{BaseURL: srv.URL, Owner: "acme", Repo: "knowledge", Token: "token", HTTP: srv.Client()}
	policy := AutoMergePolicy{Enabled: true, MaxFiles: 5, MaxBytes: 4096}
	base := AutoMergeRequest{Policy: policy, Number: 7, HeadSHA: sha, Decision: curator.DecisionUpdate, EvalPassed: true, EvidencePinned: true, Risk: "low", Blocked: func(string) bool { return false }}

	off := base
	off.Policy.Enabled = false
	got, err := gh.RequestNonSkillAutoMerge(t.Context(), off)
	if err != nil || got.Action != "refused" || got.Reason != "disabled" || sawGraph != "" {
		t.Fatalf("disabled = %+v %v graph=%s", got, err, sawGraph)
	}

	got, err = gh.RequestNonSkillAutoMerge(t.Context(), base)
	if err != nil || got.Action != "enabled" || got.Reason != "gates-passed" || got.Files != 1 {
		t.Fatalf("enabled = %+v %v", got, err)
	}
	if !strings.Contains(sawGraph, "enablePullRequestAutoMerge") || strings.Contains(sawGraph, "mergePullRequest") {
		t.Fatalf("graph = %s", sawGraph)
	}
	// The mutation pins the head the gates were evaluated at.
	if !strings.Contains(sawGraph, `"expectedHeadOid":"`+sha+`"`) || !strings.Contains(sawGraph, "expectedHeadOid:$expectedHeadOid") {
		t.Fatalf("auto-merge was enabled without pinning the head: %s", sawGraph)
	}

	// Without a head from the caller there is nothing to pin, so it is refused.
	sawGraph = ""
	unpinned := base
	unpinned.HeadSHA = ""
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), unpinned)
	if err != nil || got.Action != "refused" || got.Reason != "head-unpinned" || sawGraph != "" {
		t.Fatalf("unpinned = %+v %v graph=%s", got, err, sawGraph)
	}

	// A rename deletes its previous path: moving a skill out of skills/ is a deletion.
	listed = []map[string]string{{"filename": "events/note.md", "previous_filename": "skills/deploy/SKILL.md", "status": "renamed"}}
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), base)
	if err != nil || got.Action != "refused" || got.Reason != "deletion" || sawGraph != "" {
		t.Fatalf("rename = %+v %v graph=%s", got, err, sawGraph)
	}
	listed = []map[string]string{{"filename": "events/note.md", "status": "modified"}}

	// Turning the opt-in off disarms a pull request that is already armed.
	armed = map[string]any{"merge_method": "squash"}
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), off)
	if err != nil || got.Action != "disabled" || !strings.Contains(sawGraph, "disablePullRequestAutoMerge") {
		t.Fatalf("opt-out of an armed PR = %+v %v graph=%s", got, err, sawGraph)
	}

	// A push after arming moves the head: an armed pull request is disarmed
	// rather than left to merge a tree no gate saw. So is one whose evaluated
	// head is unknown.
	sawGraph = ""
	moved := base
	moved.HeadSHA = strings.Repeat("b", 40)
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), moved)
	if err != nil || got.Action != "disabled" || got.Reason != "stale-head" || !strings.Contains(sawGraph, "disablePullRequestAutoMerge") {
		t.Fatalf("moved head of an armed PR = %+v %v graph=%s", got, err, sawGraph)
	}
	sawGraph = ""
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), unpinned)
	if err != nil || got.Action != "disabled" || got.Reason != "head-unpinned" || !strings.Contains(sawGraph, "disablePullRequestAutoMerge") {
		t.Fatalf("unpinned armed PR = %+v %v graph=%s", got, err, sawGraph)
	}

	// Every gate that now refuses an armed pull request also disarms it, so
	// GitHub cannot merge it later.
	for name, mutate := range map[string]func(*AutoMergeRequest){
		"eval":      func(r *AutoMergeRequest) { r.EvalPassed = false },
		"withdrawn": func(r *AutoMergeRequest) { r.Blocked = func(string) bool { return true } },
		"risk":      func(r *AutoMergeRequest) { r.Risk = "medium" },
	} {
		sawGraph = ""
		req := base
		mutate(&req)
		got, err = gh.RequestNonSkillAutoMerge(t.Context(), req)
		if err != nil || got.Action != "disabled" || !strings.Contains(sawGraph, "disablePullRequestAutoMerge") {
			t.Fatalf("%s on an armed PR = %+v %v graph=%s", name, got, err, sawGraph)
		}
	}
	sawGraph = ""
	listed = []map[string]string{{"filename": "events/note.md", "previous_filename": "skills/deploy/SKILL.md", "status": "renamed"}}
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), base)
	if err != nil || got.Action != "disabled" || got.Reason != "deletion" || !strings.Contains(sawGraph, "disablePullRequestAutoMerge") {
		t.Fatalf("deletion on an armed PR = %+v %v graph=%s", got, err, sawGraph)
	}
	listed = []map[string]string{{"filename": "events/note.md", "status": "modified"}}

	// A parked re-check never arms, but it still disarms an armed pull
	// request whose head moved, and leaves one that passes armed.
	parked := base
	parked.NoArm = true
	sawGraph = ""
	parkedMoved := parked
	parkedMoved.HeadSHA = strings.Repeat("b", 40)
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), parkedMoved)
	if err != nil || got.Action != "disabled" || got.Reason != "stale-head" {
		t.Fatalf("parked moved head = %+v %v graph=%s", got, err, sawGraph)
	}
	sawGraph = ""
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), parked)
	if err != nil || got.Action != "enabled" || got.Reason != "already" || sawGraph != "" {
		t.Fatalf("parked armed PR that passes = %+v %v graph=%s", got, err, sawGraph)
	}
	armed = nil
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), parked)
	if err != nil || got.Action != "refused" || got.Reason != "parked" || sawGraph != "" {
		t.Fatalf("parked unarmed PR = %+v %v graph=%s", got, err, sawGraph)
	}

	sawGraph = ""
	killed := base
	killed.Policy.Killed = true
	got, err = gh.RequestNonSkillAutoMerge(t.Context(), killed)
	if err != nil || got.Reason != "kill-switch" || got.Action != "refused" || sawGraph != "" {
		t.Fatalf("kill = %+v %v graph=%s", got, err, sawGraph)
	}
}

func TestAutoMergeRulesRejectBypassAndBlanketOwners(t *testing.T) {
	owners := "/skills/ @humans\n**/scripts/** @humans\n"
	rules := []map[string]any{
		{"type": "pull_request", "ruleset_id": 7, "parameters": map[string]any{"required_approving_review_count": 0, "require_code_owner_review": true}},
		{"type": "non_fast_forward", "ruleset_id": 7},
		{"type": "required_status_checks", "ruleset_id": 7, "parameters": map[string]any{"required_status_checks": []map[string]string{{"context": "test"}}}},
	}
	serve := func(bypass, codeowners string, ruleSet []map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/rules/branches/main"):
				_ = json.NewEncoder(w).Encode(ruleSet)
			case strings.HasSuffix(r.URL.Path, "/rulesets/7"):
				_ = json.NewEncoder(w).Encode(map[string]string{"current_user_can_bypass": bypass})
			case strings.Contains(r.URL.Path, "/contents/CODEOWNERS"):
				if codeowners == "" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(codeowners))})
			default:
				http.NotFound(w, r)
			}
		}))
	}
	okSrv := serve("never", owners, rules)
	t.Cleanup(okSrv.Close)
	gh := &GitHub{BaseURL: okSrv.URL, Owner: "acme", Repo: "knowledge", HTTP: okSrv.Client()}
	if err := gh.VerifyPublicationRules(t.Context(), RulesPolicy{AutoMergeNonSkill: true}); err != nil {
		t.Fatal(err)
	}
	if err := gh.VerifyNoBypass(t.Context()); err != nil {
		t.Fatal(err)
	}
	bad := serve("always", owners, rules)
	t.Cleanup(bad.Close)
	gh.BaseURL = bad.URL
	gh.HTTP = bad.Client()
	if err := gh.VerifyPublicationRules(t.Context(), RulesPolicy{AutoMergeNonSkill: true}); err == nil {
		t.Fatal("bypass was accepted")
	}
	blanket := serve("never", "* @humans\n", rules)
	t.Cleanup(blanket.Close)
	gh.BaseURL = blanket.URL
	gh.HTTP = blanket.Client()
	if err := gh.VerifyPublicationRules(t.Context(), RulesPolicy{AutoMergeNonSkill: true}); err == nil {
		t.Fatal("blanket CODEOWNERS was accepted")
	}
}
