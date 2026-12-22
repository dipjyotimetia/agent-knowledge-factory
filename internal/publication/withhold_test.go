package publication

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
)

const fixturePolicy = "github://fixture/sources/policy.md"

func policyVersion(rev, content string) curator.Evidence {
	return curator.Evidence{ID: "policy@" + rev[:1], Location: fixturePolicy, Revision: rev, Digest: "digest-" + rev[:1], Classification: "policy", Content: content}
}

func serve(evidence ...curator.Evidence) func(context.Context, EvidenceQuery) (EvidenceSet, error) {
	return func(context.Context, EvidenceQuery) (EvidenceSet, error) { return evidence, nil }
}

// newCitingFixture is the control fixture with its first release citing other
// resources, supported by other evidence.
func newCitingFixture(t *testing.T, cites map[string]string, evidence ...curator.Evidence) *controlFixture {
	t.Helper()
	svc, files := heldPublicationService(t)
	for name, resource := range cites {
		files[name] = strings.Replace(files[name], fixturePolicy, resource, 1)
	}
	svc.Forge.(*publish.Memory).HumanCommit(files)
	svc.Sources = serve(evidence...)
	return controlFixtureOn(t, svc, bootstrapped(t, svc), files)
}

// release asks for a release of the current head and runs it.
func (f *controlFixture) release(t *testing.T) error {
	t.Helper()
	if _, err := f.svc.RequestRelease(t.Context(), Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	done, err := f.svc.Process(t.Context())
	if !done {
		t.Fatalf("no release ran: %v", err)
	}
	return err
}

func (f *controlFixture) served(t *testing.T) map[string]string {
	t.Helper()
	files, _, err := f.svc.servedTree(t.Context(), f.baseline(t))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// mergeProposal records a curator proposal that turns one page's marker blue,
// grounded in a policy version, and merges its pull request.
func (f *controlFixture) mergeProposal(t *testing.T, name, rev, digest string) string {
	t.Helper()
	ctx, id := t.Context(), uuid.NewString()
	head, err := f.forge.DefaultHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.CreatePullRequest(ctx, publish.Request{ExpectedBase: head, Branch: "curator/" + id,
		Files: map[string]string{name: strings.ReplaceAll(f.forge.Files()[name], "`teal`", "`blue`")}})
	if err != nil {
		t.Fatal(err)
	}
	seedProposal(t, f.svc, id, head, curator.Proposal{Decision: "update",
		Edits:           []curator.Edit{{Path: name, Old: "marker is `teal`", New: "marker is `blue`", ClaimIDs: []string{"c1"}}},
		Claims:          []curator.Claim{quoteClaim("policy", bluePolicy, "blue")},
		SourceRevisions: []curator.Source{{Location: fixturePolicy, Revision: rev, Digest: digest}}}, pr)
	if _, err := f.forge.HumanMerge(pr.Number); err != nil {
		t.Fatal(err)
	}
	return id
}

// A merged proposal whose evidence no longer validates is left out, reported
// once, and does not stop a change merged after it. It is released at the
// same head once its evidence is back.
func TestMergeWithoutValidEvidenceIsLeftOutAndOthersRelease(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	b, c := strings.Repeat("b", 40), strings.Repeat("c", 40)
	good := f.svc.Sources
	id := f.mergeProposal(t, "alpha.md", b, curator.DigestOf(bluePolicy))
	// The recorded version is gone and the current policy says something else.
	f.svc.Sources = serve(policyVersion(c, "The pipeline protocol marker is `green`."))
	f.commit(func(files map[string]string) {
		files["beta.md"] = strings.ReplaceAll(files["beta.md"], "`teal`", "`green`")
	})
	if err := f.release(t); err != nil {
		t.Fatalf("one bad merge blocked the release: %v", err)
	}
	served := f.served(t)
	if served["alpha.md"] != f.files["alpha.md"] || !strings.Contains(served["beta.md"], "`green`") {
		t.Fatalf("served alpha=%q beta=%q", served["alpha.md"], served["beta.md"])
	}
	item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", "")
	if err != nil || !strings.Contains(item.Body, "`teal`") {
		t.Fatalf("agents read %q %v", item.Body, err)
	}
	head := f.baseline(t).SHA
	got := f.withheld(t, head)
	if len(got) != 1 || got[0].Path != "alpha.md" || got[0].ProposalID != id || got[0].Reason != WithheldProposal || got[0].ServedSHA != f.base.SHA {
		t.Fatalf("withheld %+v", got)
	}
	status, err := f.svc.Status(ctx)
	if err != nil || len(status.Withheld) != 1 {
		t.Fatalf("status %+v %v", status.Withheld, err)
	}
	if n := f.count(t, `SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id::text=$2`, id); n != 0 {
		t.Fatal("a proposal that is not served was recorded as released")
	}
	// Another release that leaves the same text out does not alert again.
	f.commit(func(files map[string]string) {
		files["gamma.md"] = strings.ReplaceAll(files["gamma.md"], "`teal`", "`green`")
	})
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='publication-withheld'`); n != 1 {
		t.Fatalf("withheld audit events %d, want 1", n)
	}
	head = f.baseline(t).SHA
	if got := f.withheld(t, head); len(got) != 1 || got[0].ServedSHA != f.base.SHA {
		t.Fatalf("the approved text moved to another commit: %+v", got)
	}

	f.svc.Sources = good
	if err := f.release(t); err != nil {
		t.Fatalf("same head with its evidence back: %v", err)
	}
	if got := f.withheld(t, head); len(got) != 0 || !strings.Contains(f.served(t)["alpha.md"], "`blue`") {
		t.Fatalf("the change was not released: %+v", got)
	}
	f.verifyAudit(t)
}

// Moving a pin keeps every page that cites the old version valid, so the pages
// can follow one at a time. New text needs the current version, or has to cite
// the old one exactly.
func TestMovingAPinDoesNotBlockPagesThatCiteTheOldVersion(t *testing.T) {
	b, c := strings.Repeat("b", 40), strings.Repeat("c", 40)
	at := func(rev string) string { return "https://github.com/fixture/sources/blob/" + rev + "/policy.md" }
	old := policyVersion(b, "The pipeline protocol marker is `teal`.")
	f := newCitingFixture(t, map[string]string{"alpha.md": at(b), "beta.md": at(b)}, old)
	old.Superseded = true
	f.svc.Sources = serve(old, policyVersion(c, "The pipeline protocol marker is `blue`."))
	head := f.publish(t, blueAlpha)
	if got := f.withheld(t, head.SHA); len(got) != 0 {
		t.Fatalf("withheld %+v", got)
	}
	if served := f.served(t); !strings.Contains(served["alpha.md"], "`blue`") || !strings.Contains(served["beta.md"], at(b)) {
		t.Fatal("the release does not serve both pages")
	}
	// The old policy says "teal", and alpha cites exactly that version, so a
	// person may go back to it. gamma cites no version: it needs the current one.
	if head = f.publish(t, func(files map[string]string) {
		restoreAlpha(files)
		blueBeta(files)
	}); len(f.withheld(t, head.SHA)) != 0 {
		t.Fatalf("withheld %+v", f.withheld(t, head.SHA))
	}
	if head = f.publish(t, func(files map[string]string) {
		files["gamma.md"] = strings.ReplaceAll(files["gamma.md"], "`teal`", "`blue`")
	}); len(f.withheld(t, head.SHA)) != 0 {
		t.Fatalf("withheld %+v", f.withheld(t, head.SHA))
	}
	head = f.publish(t, func(files map[string]string) {
		files["gamma.md"] = strings.Replace(files["gamma.md"], "description: The gamma note.", "description: Gamma.", 1)
		files["gamma.md"] = strings.ReplaceAll(files["gamma.md"], "`blue`", "`teal`")
	})
	if got := f.withheld(t, head.SHA); len(got) != 1 || got[0].Path != "gamma.md" || got[0].Reason != WithheldClaims {
		t.Fatalf("withheld %+v", got)
	}
}

// A policy source whose versions are not commit hashes grounds a release.
func TestPolicyWithAnOpaqueVersionGroundsARelease(t *testing.T) {
	const loc = "notion://0123456789abcdef0123456789abcdef"
	f := newCitingFixture(t, map[string]string{"alpha.md": loc, "beta.md": loc, "gamma.md": loc},
		curator.Evidence{ID: loc, Location: loc, Revision: "2026-01-02T03:04:05.000Z", Digest: "d", Classification: "policy",
			Content: "The pipeline protocol marker is `blue`."})
	head := f.publish(t, blueAlpha)
	if got := f.withheld(t, head.SHA); len(got) != 0 {
		t.Fatalf("withheld %+v", got)
	}
}

// A change that cites a source nobody registered is left out even when its
// text is supported by one that is.
func TestCitingAnUnknownSourceIsLeftOut(t *testing.T) {
	f := newControlFixture(t)
	f.svc.Sources = serve(policyVersion(strings.Repeat("b", 40), "The pipeline protocol marker is `blue`."))
	head := f.publish(t, func(files map[string]string) {
		blueAlpha(files)
		files["alpha.md"] = strings.Replace(files["alpha.md"], "sources:\n", "sources:\n  - resource: github://stranger/repo/file.md\n", 1)
	})
	if got := f.withheld(t, head.SHA); len(got) != 1 || got[0].Path != "alpha.md" {
		t.Fatalf("withheld %+v", got)
	}
}

// The files of a skill were reviewed together, so one without evidence keeps
// the others back.
func TestASkillDirectoryIsServedWholeOrNotAtAll(t *testing.T) {
	groups := skillGroups(map[string]string{"skills/a/SKILL.md": "", "skills/a/references/x.md": "", "skills/b/SKILL.md": "", "note.md": ""})
	changed := map[string]bool{"skills/a/SKILL.md": true, "skills/a/references/x.md": true, "skills/b/SKILL.md": true, "note.md": true}
	reasons := map[string]string{"skills/a/references/x.md": WithheldClaims}
	// A pull request that touched skill a's reference and the note.
	spreadReasons(append(groups, []string{"skills/a/SKILL.md", "note.md"}), changed, reasons)
	if len(reasons) != 3 || reasons["skills/a/SKILL.md"] == "" || reasons["note.md"] == "" || reasons["skills/b/SKILL.md"] != "" {
		t.Fatalf("reasons %v", reasons)
	}
}

// A proposal is built from Git, so it still carries text a release left out.
// It is checked against what will be served, and refused when it builds on the
// text that was left out.
func TestAProposalOnAWithheldPageIsRefused(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.commit(redAlpha)
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	base := f.baseline(t)
	other := f.forge.Files()
	blueBeta(other)
	receipt, err := f.svc.EvaluateCandidate(ctx, "", base.SHA, other)
	if err != nil || len(receipt.Withheld) != 1 {
		t.Fatalf("a change elsewhere: %+v %v", receipt, err)
	}
	same := f.forge.Files()
	same["alpha.md"] = strings.ReplaceAll(same["alpha.md"], "`red`", "`blue`")
	if receipt, err := f.svc.EvaluateCandidate(ctx, "", base.SHA, same); !errors.Is(err, ErrRejected) || receipt.Reason != "withheld-path" {
		t.Fatalf("a change to the withheld page: %q %v", receipt.Reason, err)
	}
}

// Rolling back to a release that left a file out serves the same approved
// text again, and a resume evaluates the head from there.
func TestRollbackToAReleaseWithWithheldFiles(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.commit(redAlpha)
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	target := f.baseline(t)
	want := f.withheld(t, target.SHA)
	next := f.publish(t, blueBeta)
	if _, err := f.control.Rollback(ctx, f.req(next.Generation, "bad-release", target.SHA)); err != nil {
		t.Fatal(err)
	}
	if got := f.withheld(t, target.SHA); !slices.Equal(got, want) {
		t.Fatalf("after rollback %+v, want %+v", got, want)
	}
	item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", "")
	if err != nil || !strings.Contains(item.Body, "`teal`") {
		t.Fatalf("agents read %q %v", item.Body, err)
	}
	held := f.baseline(t)
	if _, err := f.control.Resume(ctx, f.req(held.Generation, "remediation-reviewed", "")); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("resume: %t %v", done, err)
	}
	if got := f.withheld(t, next.SHA); !slices.Equal(got, want) {
		t.Fatalf("after resume %+v, want %+v", got, want)
	}
	if !strings.Contains(f.served(t)["beta.md"], "`blue`") {
		t.Fatal("the resumed release lost the good change")
	}
	f.verifyAudit(t)
}

// Quarantined text stays denied while Git carries it, also where the release
// would leave it out anyway.
func TestQuarantineOfAWithheldChangeHoldsTheHeadUntilItLeavesGit(t *testing.T) {
	f := newControlFixture(t)
	bad := f.commit(redAlpha)
	if _, err := f.control.Quarantine(t.Context(), f.req(f.base.Generation, "security-review", bad)); err != nil {
		t.Fatal(err)
	}
	f.commit(blueBeta)
	if err := f.release(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("a head with quarantined text: %v", err)
	}
	f.commit(func(files map[string]string) { files["alpha.md"] = f.files["alpha.md"] })
	if err := f.release(t); err != nil {
		t.Fatalf("after the text left Git: %v", err)
	}
}

// Text served in place of a withheld file comes from an older commit, so a
// quarantine of that commit denies every release that would serve it.
func TestQuarantinedTextIsNotServedInPlaceOfAWithheldFile(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	bad := f.publish(t, blueAlpha)
	// A direct push nobody can support: the release keeps serving blue.
	f.commit(func(files map[string]string) {
		files["alpha.md"] = strings.ReplaceAll(files["alpha.md"], "`blue`", "`red`")
	})
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	fallback := f.baseline(t)
	if !strings.Contains(f.served(t)["alpha.md"], "`blue`") {
		t.Fatal("the fixture does not serve the older text")
	}
	last := f.publish(t, blueBeta)
	if _, err := f.control.Quarantine(ctx, f.req(last.Generation, "security-review", bad.SHA)); err != nil {
		t.Fatal(err)
	}
	after := f.baseline(t)
	if after.SHA == fallback.SHA || after.SHA == last.SHA {
		t.Fatalf("still serving the quarantined text from %s", after.SHA)
	}
	if after.ReleaseID != "" && strings.Contains(f.served(t)["alpha.md"], "`blue`") {
		t.Fatal("the quarantined text is served")
	}
	if _, err := f.control.Rollback(ctx, f.req(after.Generation, "other", fallback.SHA)); err == nil {
		t.Fatal("rolled back to a release that serves the quarantined text")
	}
}

// When a quarantine leaves nothing safe to serve, the record of what the last
// release left out goes with the pointer. The next release must not serve that
// text as if it were approved.
func TestWithheldTextIsNotServedAfterThePointerWasCleared(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.commit(redAlpha)
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	if got := f.withheld(t, f.baseline(t).SHA); len(got) != 1 {
		t.Fatalf("withheld %+v", got)
	}
	f.tamper(t, `UPDATE workspaces SET published_sha='',active_release_id=NULL,active_publication_receipt_id=NULL,
		publication_generation=publication_generation+1 WHERE id=$1`)
	if err := f.release(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("released with withheld text and no baseline: %v", err)
	}
	if got := f.baseline(t); got.ReleaseID != "" {
		t.Fatalf("serving %+v", got)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); err == nil {
		t.Fatal("agents can read the withheld text")
	}
	f.commit(func(files map[string]string) { files["alpha.md"] = f.files["alpha.md"] })
	if err := f.release(t); err != nil {
		t.Fatalf("after the text left Git: %v", err)
	}
}

// The first release has no approved text to fall back to, so a merged proposal
// that no longer validates stops it.
func TestFirstReleaseRefusesAMergedProposalWithoutEvidence(t *testing.T) {
	f := newControlFixture(t)
	f.mergeProposal(t, "alpha.md", strings.Repeat("b", 40), "another-digest")
	f.tamper(t, `UPDATE workspaces SET published_sha='',active_release_id=NULL,active_publication_receipt_id=NULL,
		publication_generation=publication_generation+1 WHERE id=$1`)
	if err := f.release(t); !errors.Is(err, ErrRejected) {
		t.Fatalf("released an unvalidated proposal: %v", err)
	}
}

// A pull request opened before unsupported text was merged still has the older
// page. It did not touch it, so it can be evaluated.
func TestAProposalOpenedBeforeAWithheldMergeIsEvaluated(t *testing.T) {
	f := newControlFixture(t)
	ctx, id := t.Context(), uuid.NewString()
	start := f.base.SHA
	files := map[string]string{"beta.md": strings.ReplaceAll(f.files["beta.md"], "`teal`", "`blue`")}
	pr, err := f.forge.CreatePullRequest(ctx, publish.Request{ExpectedBase: start, Branch: "curator/" + id, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	seedProposal(t, f.svc, id, start, curator.Proposal{Decision: "update",
		Edits:           []curator.Edit{{Path: "beta.md", Old: "marker is `teal`", New: "marker is `blue`", ClaimIDs: []string{"c1"}}},
		Claims:          []curator.Claim{quoteClaim("policy", bluePolicy, "blue")},
		SourceRevisions: []curator.Source{{Location: fixturePolicy, Revision: strings.Repeat("b", 40), Digest: curator.DigestOf(bluePolicy)}}}, pr)
	f.commit(redAlpha)
	if err := f.release(t); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "pr-head", PRNumber: pr.Number}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("a proposal that does not touch the withheld page: %t %v", done, err)
	}
}

// A release that panics uses up its attempts like any other failure, instead
// of being claimed again after every lease.
func TestAReleaseThatPanicsIsRetired(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.commit(blueBeta)
	good := f.svc.Sources
	f.svc.Sources = func(context.Context, EvidenceQuery) (EvidenceSet, error) { panic("a document broke the parser") }
	f.svc.MaxAttempts = 2
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if done, err := f.svc.Process(ctx); !done || !errors.Is(err, cliutil.ErrPanicked) {
			t.Fatalf("processed=%t err=%v", done, err)
		}
		f.tamper(t, `UPDATE publication_operations SET available_at=now() WHERE workspace_id=$1 AND state='queued'`)
	}
	if n := f.count(t, `SELECT count(*) FROM publication_operations WHERE workspace_id=$1 AND state='rejected' AND attempts=2`); n != 1 {
		t.Fatalf("retired operations %d, want 1", n)
	}
	f.svc.Sources = good
	f.publish(t, blueBeta)
}
