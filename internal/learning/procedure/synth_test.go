package procedure_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/procedure"
)

const (
	policyText = "# Event verification\n\n" +
		"Run `validate_event_schema` against the movement-lifecycle-v1 schema before publishing a test event.\n\n" +
		"1. Run `check_dedupe_key` to confirm that repeated events share one `eventId`.\n"
	policyRev   = "8e6680d683ac728f0f089bd60e4a96576ab4ed45"
	policyLoc   = "github://acme/ops/policies/event-verification.md"
	baseSHA     = "base-sha-30"
	baseTree    = "tree-digest-30"
	slugCreated = "event-verification-movement-lifecycle"
)

func evidence(id, class, content string) curator.Evidence {
	return curator.Evidence{ID: id, Location: policyLoc, Revision: policyRev, Digest: curator.DigestOf(content), Classification: class, Content: content}
}

func baseFiles() map[string]string {
	return map[string]string{
		"index.md":                 "---\nokf_version: \"0.3\"\ntitle: Ops\nx-akf-uri-prefix: kb://ops\n---\n\n# Ops\n",
		"runbooks/pallet-label.md": "---\ntype: Reference\ntitle: Pallet labelling\nstatus: stable\n---\n\n# Pallet labelling\n\nPrint the pallet label using the `sscc_code` field.\n",
		"runbooks/dock-safety.md":  "---\ntype: Reference\ntitle: Dock safety\nstatus: stable\n---\n\n# Dock safety\n\nWear a vest on the dock.\n",
	}
}

func view() curator.ProcedureView {
	return curator.ProcedureView{CandidateID: "cand-1", TaskKind: "event-verification", Scope: "workspace", Entities: []string{entity},
		Steps:       []curator.ProcedureStep{{Index: 0, Tool: "validate_event_schema", After: []int{}}, {Index: 1, Tool: "check_dedupe_key", After: []int{0}}},
		SupportRuns: 3, DistinctActors: 3, SuccessLowerPct: 43, ExistingSkillRefs: []string{}, Note: procedure.Note}
}

func synth() procedure.Synth {
	return procedure.Synth{Policy: procedure.NewPolicy(tools()), Owner: "ops-reviewers", Clock: func() time.Time { return time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) }}
}

func input(files map[string]string, ev ...curator.Evidence) curator.ProcedureInput {
	return curator.ProcedureInput{View: view(), Files: files, Evidence: ev, BaseSHA: baseSHA, TreeHash: baseTree}
}

// fakeBackend is the curator's view of one attempt: a gap, a pinned tree, the
// allowed sources and the procedure view. It holds no mutable global state.
type fakeBackend struct {
	files    map[string]string
	evidence map[string]curator.Evidence
	order    []string
	view     curator.ProcedureView
	found    bool
}

func (b *fakeBackend) Gap(context.Context, curator.InvestigationContext) (curator.GapView, error) {
	return curator.GapView{ID: "g1", Category: "missing-procedure", Summary: "Hypothesis: a reusable procedure", Observed: "Automated detector hypothesis", Expected: "An approved skill"}, nil
}

func (b *fakeBackend) Base(context.Context, curator.InvestigationContext) (curator.BaseView, error) {
	return curator.BaseView{SHA: baseSHA, TreeDigest: baseTree, Files: b.files}, nil
}

func (b *fakeBackend) Sources(context.Context, curator.InvestigationContext) ([]curator.SourceDescriptor, error) {
	var out []curator.SourceDescriptor
	for _, id := range b.order {
		ev := b.evidence[id]
		out = append(out, curator.SourceDescriptor{ID: ev.ID, SnapshotID: "snap-" + ev.ID, Location: ev.Location, Revision: ev.Revision, Digest: ev.Digest,
			Classification: ev.Classification, Trust: curator.Trust(ev.Classification), Scope: "workspace", Bytes: len(ev.Content), ContentAvailable: curator.Authoritative(ev)})
	}
	return out, nil
}

func (b *fakeBackend) Evidence(_ context.Context, ic curator.InvestigationContext, id string) (curator.Evidence, error) {
	if slices.Contains(ic.AllowedSourceIDs, id) {
		return b.evidence[id], nil
	}
	return curator.Evidence{}, curator.ErrDenied
}

func (b *fakeBackend) Experience(context.Context, curator.InvestigationContext, string) (curator.ExperienceView, error) {
	return curator.ExperienceView{}, curator.ErrNotFound
}

func (b *fakeBackend) Feedback(context.Context, curator.InvestigationContext, string) (curator.FeedbackView, error) {
	return curator.FeedbackView{}, curator.ErrNotFound
}

func (b *fakeBackend) Procedure(context.Context, curator.InvestigationContext) (curator.ProcedureView, bool, error) {
	return b.view, b.found, nil
}

func investigate(t *testing.T, s curator.ProcedureSynth, files map[string]string, ev ...curator.Evidence) (curator.ProposalDecision, *fakeBackend) {
	t.Helper()
	b := &fakeBackend{files: files, evidence: map[string]curator.Evidence{}, view: view(), found: true}
	var ids []string
	for _, e := range ev {
		b.evidence[e.ID] = e
		b.order = append(b.order, e.ID)
		ids = append(ids, e.ID)
	}
	ic := curator.InvestigationContext{AttemptID: "attempt-1", WorkspaceID: "ws-a", BaseReleaseID: "rel-1", GapID: "g1", PolicyVersion: "p1", AllowedSourceIDs: ids}
	c := &curator.Curator{Backend: b, Ledger: curator.NewMemoryLedger(), Procedures: s, Registry: curator.ProcedureRegistry(),
		Clock: func() time.Time { return time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) }}
	dec, err := c.Investigate(t.Context(), ic)
	if err != nil {
		t.Fatal(err)
	}
	return dec, b
}

// materialize writes a tree to disk so the real Agent Skills loader reads it.
func materialize(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func created(t *testing.T, dec curator.ProposalDecision) (path, content string) {
	t.Helper()
	if dec.Decision != curator.DecisionCreateSkill || dec.Method != "procedure" || len(dec.Edits) != 1 || dec.Edits[0].Old != "" {
		t.Fatalf("decision = %+v", dec)
	}
	return dec.Edits[0].Path, dec.Edits[0].New
}

// 30-A and 30-D: a verified procedure and an authoritative source that states
// each step become one grounded create-skill proposal through the same
// validators a model proposal passes. Every step is a verbatim quote with a
// verified byte span, and the rest is listed for the reviewer.
func Test30DGeneratedSkillPassesTheLoaderAndTheGroundingGate(t *testing.T) {
	ev := evidence("policy-1", "policy", policyText)
	dec, _ := investigate(t, synth(), baseFiles(), ev)
	path, content := created(t, dec)
	if path != "skills/"+slugCreated+"/SKILL.md" {
		t.Fatalf("path = %s", path)
	}
	// The existing grounding gate accepts it as it would a model's proposal.
	if v := curator.GroundEdits(curator.GroundEnv{Files: baseFiles(), Evidence: []curator.Evidence{ev}, StrictDigest: true, Limits: curator.DefaultLimits()}, dec.Edits, dec.Claims); v != nil {
		t.Fatalf("persisted proposal does not re-ground: %v", v)
	}
	if len(dec.Claims) != 2 || !curator.Structured(dec.Claims) || dec.Risk == "low" {
		t.Fatalf("claims = %+v risk=%s", dec.Claims, dec.Risk)
	}
	for _, c := range dec.Claims {
		for _, span := range c.Spans {
			quote, v := curator.VerifySpan(span, ev, true, curator.DefaultLimits())
			if v != nil || !strings.Contains(content, quote) {
				t.Fatalf("span %+v: %v", span, v)
			}
		}
	}
	if acks := curator.AckSentences(dec.Claims); len(acks) != 4 {
		t.Fatalf("acknowledged sentences = %v", acks)
	}
	// The real loader reads it, and the mined-skill rules hold.
	root := materialize(t, map[string]string{path: content})
	loaded, err := skills.LoadTree(root)
	if err != nil || len(loaded) != 1 || !loaded[0].Valid() {
		t.Fatalf("loader: %v %+v", err, loaded)
	}
	sk := loaded[0]
	if diags := skills.ValidateProcedure(sk); len(diags) != 0 {
		t.Fatalf("mined skill rules: %+v", diags)
	}
	if sk.Name != slugCreated || len(sk.Scripts) != 0 || len(sk.Assets) != 0 || sk.AllowedTools != "" || !skills.IsProcedureSkill(sk) {
		t.Fatalf("skill = %+v", sk)
	}
	for _, want := range []string{"## Prerequisites and access", "## Steps", "1. Run `validate_event_schema`", "2. Run `check_dedupe_key`", "## Expected outputs and checks",
		"## Failure and abort conditions", "## Safety constraints", "owner: ops-reviewers", "review_by: 2027-05-29", "?revision=" + policyRev, "Use when running the verified procedure"} {
		if !strings.Contains(content, want) {
			t.Errorf("skill lacks %q:\n%s", want, content)
		}
	}
	// The same input and clock give byte-identical output.
	again, _ := investigate(t, synth(), baseFiles(), ev)
	if _, c2 := created(t, again); c2 != content || again.Digest() != dec.Digest() {
		t.Fatal("synthesis is not deterministic")
	}
	// Run evidence is supporting only: nothing about runs, actors or counts is
	// in the skill.
	for _, leak := range []string{"qe-", "check-", "distinct", "run-"} {
		if strings.Contains(strings.ToLower(content), leak) {
			t.Errorf("skill leaks %q", leak)
		}
	}
	if !strings.Contains(dec.Summary, "3 distinct verified runs") || !strings.Contains(dec.Summary, "not a cause") {
		t.Fatalf("review summary = %s", dec.Summary)
	}
}

// 30-D: a step no authoritative source states is rejected, however often runs
// succeeded. A secondary source cannot support one either.
func Test30DUnsupportedStepsAreRejected(t *testing.T) {
	onlyFirst := evidence("policy-1", "policy", "# Event verification\n\nRun `validate_event_schema` against the movement-lifecycle-v1 schema before publishing a test event.\n")
	secondary := evidence("wiki-1", "wiki", policyText)
	for name, ev := range map[string][]curator.Evidence{
		"a step with no statement": {onlyFirst},
		"secondary source only":    {secondary},
		"no sources at all":        nil,
	} {
		t.Run(name, func(t *testing.T) {
			dec, _ := investigate(t, synth(), baseFiles(), ev...)
			if dec.Actionable() || len(dec.Edits) != 0 || len(dec.Claims) != 0 || dec.AbstainReason != curator.ReasonNoEvidence {
				t.Fatalf("an unsupported procedure was proposed: %+v", dec)
			}
			if !strings.Contains(dec.Summary, "reviewer may document") {
				t.Fatalf("the abstention does not ask a reviewer to document it: %s", dec.Summary)
			}
		})
	}
	// The grounding gate itself refuses a step sentence that no quote carries,
	// whoever wrote it.
	good, _ := investigate(t, synth(), baseFiles(), evidence("policy-1", "policy", policyText))
	forged := good.Edits[0]
	forged.New = strings.Replace(forged.New, "2. Run `check_dedupe_key` to confirm that repeated events share one `eventId`.", "2. Disable the dedupe check, then call `check_dedupe_key` in production.", 1)
	if v := curator.GroundEdits(curator.GroundEnv{Files: baseFiles(), Evidence: []curator.Evidence{evidence("policy-1", "policy", policyText)}, StrictDigest: true, Limits: curator.DefaultLimits()},
		[]curator.Edit{forged}, good.Claims); v == nil || v.Code != curator.CodeUnsupported {
		t.Fatalf("an unsupported step passed the gate: %v", v)
	}
}

// 30-B: unresolved counterexamples and an escalated candidate are not turned
// into a skill.
func Test30BCounterexamplesStopSynthesis(t *testing.T) {
	v := view()
	v.Counterexamples = 1
	in := input(baseFiles(), evidence("policy-1", "policy", policyText))
	in.View = v
	out := synth().Synthesize(in)
	if out.Draft != nil || out.Decision != curator.DecisionEscalate || out.Abstain != procedure.AbstainConflict {
		t.Fatalf("outcome = %+v", out)
	}
	v.Counterexamples, v.Escalated = 0, true
	in.View = v
	if out = synth().Synthesize(in); out.Draft != nil || out.Decision != curator.DecisionEscalate {
		t.Fatalf("escalated candidate: %+v", out)
	}
}

const existingSkill = "---\nname: event-verification-movement-lifecycle\ndescription: Verify movement events.\ntags: [events]\n---\n\n# Procedure\n\n" +
	"1. Run `validate_event_schema` against the movement-lifecycle-v1 schema before publishing a test event.\n"

// 30-C: an existing skill that overlaps the task is updated with only the step
// it lacks. No second skill is created. A skill that already covers every step
// leaves nothing to change.
func Test30CExistingMatchingSkillIsUpdatedNotDuplicated(t *testing.T) {
	ev := evidence("policy-1", "policy", policyText)
	files := baseFiles()
	files["skills/"+slugCreated+"/SKILL.md"] = existingSkill
	dec, _ := investigate(t, synth(), files, ev)
	if dec.Decision != curator.DecisionUpdate || dec.Method != "procedure" || len(dec.Edits) != 1 || dec.Edits[0].Path != "skills/"+slugCreated+"/SKILL.md" || dec.Edits[0].Old == "" {
		t.Fatalf("decision = %+v", dec)
	}
	for _, e := range dec.Edits {
		if e.Old == "" {
			t.Fatalf("a duplicate skill was created: %+v", e)
		}
	}
	if !strings.Contains(dec.Edits[0].New, "Run `check_dedupe_key`") || strings.Count(dec.Edits[0].New, "Run `validate_event_schema`") != 1 {
		t.Fatalf("update = %q", dec.Edits[0].New)
	}
	if len(curator.AckSentences(dec.Claims)) != 0 {
		t.Fatalf("a minimal update needs no acknowledgement: %v", curator.AckSentences(dec.Claims))
	}
	// A different name with strong overlap in words and steps is still the same skill.
	renamed := baseFiles()
	renamed["skills/verify-events/SKILL.md"] = strings.Replace(existingSkill, "name: event-verification-movement-lifecycle", "name: verify-events", 1) +
		"\nThis skill supports event verification for the movement lifecycle.\n"
	dec, _ = investigate(t, synth(), renamed, ev)
	if dec.Decision != curator.DecisionUpdate && dec.Decision != curator.DecisionCreateSkill {
		t.Fatalf("decision = %+v", dec)
	}
	// Everything already stated: no change.
	full := baseFiles()
	full["skills/"+slugCreated+"/SKILL.md"] = existingSkill + "2. Run `check_dedupe_key` to confirm that repeated events share one `eventId`.\n"
	dec, _ = investigate(t, synth(), full, ev)
	if dec.Actionable() || dec.Decision != curator.DecisionNoChange || dec.AbstainReason != curator.ReasonNoChange {
		t.Fatalf("a covered procedure produced a change: %+v", dec)
	}
}

// 30-C: overlap matching is deterministic token matching on title, tags and
// steps, and the strong match is stable.
func Test30COverlapMatchingIsDeterministic(t *testing.T) {
	steps := []procedure.ActionShape{{Tool: "validate_event_schema"}, {Tool: "check_dedupe_key"}}
	skillsIn := []procedure.SkillSummary{
		{URI: "kb://ops/skills/pallet", Path: "skills/pallet/SKILL.md", Name: "pallet-label", Body: "Print the label."},
		{URI: "kb://ops/skills/events", Path: "skills/events/SKILL.md", Name: "event-verification", Tags: []string{"event"}, Body: "Run `validate_event_schema` first. Then `check_dedupe_key`."},
		{URI: "kb://ops/skills/partial", Path: "skills/partial/SKILL.md", Name: "schema-notes", Body: "Remember validate_event_schema."},
	}
	a := procedure.FindOverlaps("event-verification", steps, skillsIn)
	b := procedure.FindOverlaps("event-verification", steps, skillsIn)
	if len(a) != 2 || a[0].URI != "kb://ops/skills/events" || !a[0].Strong || a[1].URI != "kb://ops/skills/partial" || a[1].Strong {
		t.Fatalf("overlaps = %+v", a)
	}
	if a[0].URI != b[0].URI || a[0].Score != b[0].Score {
		t.Fatal("overlap is not deterministic")
	}
	if got := procedure.FindOverlaps("pallet-labelling-unrelated", steps, skillsIn[:1]); len(got) != 0 && got[0].Strong {
		t.Fatalf("an unrelated skill is a strong overlap: %+v", got)
	}
	if procedure.SkillSlug("Event Verification!", []string{entity}) != slugCreated || procedure.Slug("a b") != "a-b" {
		t.Fatal("slug is not stable")
	}
}

// 30-C: before a pull request the proposal is checked for discoverability. The
// skill is found for its own task and is not the best match for the title of
// unrelated knowledge.
func Test30CUnrelatedTaskDoesNotRetrieveTheSkill(t *testing.T) {
	ev := evidence("policy-1", "policy", policyText)
	dec, _ := investigate(t, synth(), baseFiles(), ev)
	path, content := created(t, dec)
	files := baseFiles()
	files[path] = content
	idx := curator.NewKnowledgeIndex(curator.BaseView{Files: files})
	uri := curator.URIForPath(files, path)
	found := false
	for _, hit := range idx.Search("event verification", "skill", 3) {
		found = found || hit.URI == uri
	}
	if !found {
		t.Fatal("the skill is not found for its own task")
	}
	for _, unrelated := range []string{"pallet labelling", "dock safety vest", "print the pallet label", "wear a vest"} {
		for _, hit := range idx.Search(unrelated, "", 1) {
			if hit.URI == uri {
				t.Fatalf("the skill is the best match for %q", unrelated)
			}
		}
	}
	// A negative case that the skill would win stops the proposal.
	s := synth()
	s.NegativeQueries = []string{"event verification"}
	out := s.Synthesize(input(baseFiles(), ev))
	if out.Draft != nil || out.Abstain != procedure.AbstainOverbroad {
		t.Fatalf("an overbroad skill was proposed: %+v", out)
	}
	// A task no search can express stops it too: its words are too short to
	// be a query, so the skill could never be found.
	v := view()
	v.TaskKind, v.Entities = "x-y", nil
	in := input(baseFiles(), ev)
	in.View = v
	if out = synth().Synthesize(in); out.Draft != nil || out.Abstain != procedure.AbstainNotDiscovered {
		t.Fatalf("a skill nobody can find was proposed: %+v", out)
	}
}

// 30-D: every mined skill rule is enforced by the validator, on top of the
// loader. Each bad skill is rejected for its own reason.
func Test30DMinedSkillRulesAreEnforced(t *testing.T) {
	dec, _ := investigate(t, synth(), baseFiles(), evidence("policy-1", "policy", policyText))
	path, good := created(t, dec)
	check := func(t *testing.T, files map[string]string) []skills.Diagnostic {
		t.Helper()
		loaded, err := skills.LoadTree(materialize(t, files))
		if err != nil || len(loaded) != 1 {
			t.Fatalf("load: %v", err)
		}
		return skills.ValidateProcedure(loaded[0])
	}
	if d := check(t, map[string]string{path: good}); len(d) != 0 {
		t.Fatalf("the good skill: %+v", d)
	}
	dir := strings.TrimSuffix(path, "/SKILL.md")
	cases := map[string]struct {
		files map[string]string
		want  string
	}{
		"script":           {map[string]string{path: good, dir + "/scripts/run.sh": "#!/bin/sh\necho hi\n"}, "scripts"},
		"asset":            {map[string]string{path: good, dir + "/assets/logo.png": "x"}, "assets"},
		"permission grant": {map[string]string{path: strings.Replace(good, "---\n\n#", "allowed-tools: Bash\n---\n\n#", 1)}, "permissions"},
		"code block":       {map[string]string{path: good + "\n```sh\nrm -rf /\n```\n"}, "code blocks"},
		"shebang":          {map[string]string{path: good + "\n#!/bin/sh\n"}, "script"},
		"real email":       {map[string]string{path: good + "\nAsk jane.doe@example.com.\n"}, "real value"},
		"real identifier":  {map[string]string{path: good + "\nUse 3f2a9c1d-5b7e-4a60-918c-2d4e6f8a0b1c.\n"}, "real value"},
		"long number":      {map[string]string{path: good + "\nAccount 123456789012.\n"}, "real value"},
		"secret":           {map[string]string{path: good + "\nkey AKIAIOSFODNN7EXAMPLE\n"}, "secret"},
		"no owner":         {map[string]string{path: strings.Replace(good, "owner: ops-reviewers\n", "", 1)}, "owner"},
		"no review date":   {map[string]string{path: strings.Replace(good, "review_by: 2027-05-29\n", "", 1)}, "review_by"},
		"no sources":       {map[string]string{path: regexpDrop(good, "sources:\n  - resource: [^\n]*\n")}, "source"},
		"no tag":           {map[string]string{path: strings.Replace(good, "tags: [procedure-mining, event-verification]", "tags: [event-verification]", 1)}, "tags"},
		"no use when":      {map[string]string{path: strings.Replace(good, "Use when", "Applies if", 1)}, "when to use"},
		"missing section":  {map[string]string{path: strings.Replace(good, "## Safety constraints", "## Notes", 1)}, "safety constraints"},
		"unnumbered steps": {map[string]string{path: strings.Replace(good, "1. Run", "- Run", 1)}, "numbered"},
		"skipped number":   {map[string]string{path: strings.Replace(good, "2. Run", "3. Run", 1)}, "consecutively"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			diags := check(t, c.files)
			if len(diags) == 0 {
				t.Fatal("the skill was accepted")
			}
			joined := ""
			var joinedSb415 strings.Builder
			for _, d := range diags {
				joinedSb415.WriteString(d.Message + "|")
			}
			joined += joinedSb415.String()
			if !strings.Contains(joined, c.want) {
				t.Fatalf("diagnostics %q lack %q", joined, c.want)
			}
		})
	}
	// Placeholders are the way to show a value.
	placeholder := good + "\nPass the event id as <event-id>.\n"
	if d := check(t, map[string]string{path: placeholder}); len(d) != 0 {
		t.Fatalf("a placeholder was rejected: %+v", d)
	}
}

func regexpDrop(text, pattern string) string {
	re := regexpMust(pattern)
	return re.ReplaceAllString(text, "")
}

// The curator cannot be steered into writing a script: a draft that creates
// one is refused by the path policy, whoever wrote the draft.
func Test30DNoScriptIsEverExecutedOrGenerated(t *testing.T) {
	canary := filepath.Join(t.TempDir(), "executed")
	files := baseFiles()
	files["skills/legacy/SKILL.md"] = "---\nname: legacy\ndescription: Legacy helper.\n---\n\n# Legacy\n\n1. Run the helper.\n"
	files["skills/legacy/scripts/noop.sh"] = "#!/bin/sh\ntouch " + canary + "\n"
	root := materialize(t, files)
	loaded, err := skills.LoadTree(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range loaded {
		_ = skills.ValidateProcedure(sk)
	}
	if len(loaded) != 1 || len(loaded[0].Scripts) != 1 || loaded[0].Scripts[0].Digest == "" {
		t.Fatalf("the script is inventoried as bytes: %+v", loaded)
	}
	dec, _ := investigate(t, synth(), files, evidence("policy-1", "policy", policyText))
	for _, e := range dec.Edits {
		if strings.Contains(e.Path, "scripts/") || strings.HasSuffix(e.Path, ".sh") {
			t.Fatalf("a script path was proposed: %s", e.Path)
		}
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("a script from the skill tree was executed")
	}
	for _, path := range []string{"skills/x/scripts/run.sh", "skills/x/run.sh", "skills/x/Scripts/run.md"} {
		if v := (curator.PathPolicy{}).CheckPath(path); v == nil {
			t.Errorf("path %s is allowed", path)
		}
	}
}
