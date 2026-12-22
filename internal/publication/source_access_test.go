package publication

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

const (
	policyLoc = "github://fixture/sources/policy.md"
	otherLoc  = "github://fixture/other/other.md"
)

// sourceFixture is the 25-series release fixture with two registered,
// shareable sources and source enforcement on. Alpha and gamma cite the policy
// source and beta cites the other one. The first release, R0, was installed
// with enforcement off, so it is a release without links. R1 is a
// grounded edit installed with enforcement on, so it has its links.
func sourceFixture(t *testing.T) *controlFixture { return sourceFixtureWith(t, nil) }

// sourceFixtureWith adds files to the bootstrap tree. data-access contracts uses it to start
// with a data-access page, which can only enter a release through a bootstrap
// or a mapped proposal.
func sourceFixtureWith(t *testing.T, extra map[string]string) *controlFixture {
	t.Helper()
	ctx := t.Context()
	svc, files := heldPublicationService(t)
	forge := svc.Forge.(*publish.Memory)
	files["beta.md"] = strings.ReplaceAll(files["beta.md"], policyLoc, otherLoc)
	maps.Copy(files, extra)
	forge.HumanCommit(files)
	svc.Sources = func(context.Context, EvidenceQuery) (EvidenceSet, error) {
		return EvidenceSet{
			{ID: "policy", Location: policyLoc, Revision: strings.Repeat("b", 40), Digest: "d1", Classification: "policy", Content: "The pipeline protocol marker is `blue`."},
			{ID: "other", Location: otherLoc, Revision: strings.Repeat("c", 40), Digest: "d2", Classification: "policy", Content: "The pipeline protocol marker is `blue`."},
		}, nil
	}
	admin, _ := testutil.OpenMigrated(t)
	if err := admin.WithWorkspace(ctx, svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, svc.Workspace)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestRelease(ctx, Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if done, err := svc.Process(ctx); !done || err != nil {
		t.Fatalf("bootstrap: done=%t err=%v", done, err)
	}
	base, err := svc.Baseline(ctx)
	if err != nil || base.ReleaseID == "" {
		t.Fatalf("bootstrap baseline %+v %v", base, err)
	}
	f := &controlFixture{svc: svc, forge: forge, admin: admin, files: files, base: base}
	f.ops = f.operatorService(t, forge)
	operator, err := NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	if f.control, err = NewControl(f.ops, operator); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Service{f.svc, f.ops} {
		s.EnforceSources = true
	}
	cfg := []config.Source{
		{ID: "policy", Provider: "github", Owner: "fixture", Repo: "sources", PinSHA: strings.Repeat("b", 40), AllowPaths: []string{"policy.md"}, Paths: []string{"policy.md"}, WorkspaceShareable: true},
		{ID: "other", Provider: "github", Owner: "fixture", Repo: "other", PinSHA: strings.Repeat("c", 40), AllowPaths: []string{"other.md"}, Paths: []string{"other.md"}, WorkspaceShareable: true},
	}
	if _, err := f.store().Reconcile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"policy", "other"} {
		f.allow(t, id, time.Hour)
	}
	f.publish(t, blueAlpha)
	return f
}

func (f *controlFixture) store() sources.Store {
	return sources.Store{DB: f.svc.DB, Workspace: f.svc.Workspace}
}

func (f *controlFixture) allow(t *testing.T, id string, ttl time.Duration) {
	t.Helper()
	if err := f.svc.DB.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return sources.SetAllowTx(ctx, tx, f.svc.Workspace, id, "provider", "ok", time.Now().UTC(), time.Now().UTC().Add(ttl))
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *controlFixture) revoke(t *testing.T, req sources.RevokeRequest) sources.RevokeResult {
	t.Helper()
	if req.Kind == "" {
		req.Kind, req.Reason, req.Actor, req.Purge = sources.KindOperator, "test-revocation", "ops-alice", true
	}
	res, err := f.store().Revoke(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *controlFixture) get(uri string) error {
	_, err := f.svc.Index.Get(context.Background(), f.svc.Workspace, uri, "")
	return err
}

func (f *controlFixture) hits(t *testing.T) map[string]bool {
	t.Helper()
	hits, err := f.svc.Index.Search(t.Context(), f.svc.Workspace, "pipeline protocol", "", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	out := map[string]bool{}
	for _, h := range hits {
		out[h.URI] = true
	}
	return out
}

// 31-E: a release installs its reverse links, keyed by release and URI.
func Test31EReleaseInstallsReverseLinks(t *testing.T) {
	f := sourceFixture(t)
	base := f.baseline(t)
	links, err := f.store().LinksFor(t.Context(), base.ReleaseID, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range links {
		got[l.KnowledgeURI+"|"+l.SourceID] = l.Location
		if l.State != "active" {
			t.Fatalf("a fresh link is %s: %+v", l.State, l)
		}
	}
	for key, want := range map[string]string{"kb://release/alpha|policy": policyLoc, "kb://release/beta|other": otherLoc, "kb://release/gamma|policy": policyLoc} {
		if got[key] != want {
			t.Fatalf("link %s = %q, want %q (links: %v)", key, got[key], want, got)
		}
	}
	if _, bad := got["kb://release/beta|policy"]; bad {
		t.Fatal("beta is linked to a source it does not cite")
	}
	if n := f.count(t, `SELECT count(*) FROM release_source_manifests WHERE workspace_id=$1 AND release_id=$2::uuid AND state='complete'`, base.ReleaseID); n != 1 {
		t.Fatalf("manifests = %d", n)
	}
	items, err := f.store().ItemsFromSource(t.Context(), base.ReleaseID, "policy", "")
	if err != nil || len(items) != 2 {
		t.Fatalf("items from policy: %v %v", items, err)
	}
}

// 31-E: revocation while the release is active withdraws exactly the items
// that cite the source, at the next read, and unrelated knowledge keeps being
// served. The generation advances and no hold is needed because the links are
// complete.
func Test31ERevocationWhileActiveWithdrawsOnlyAffectedItems(t *testing.T) {
	f := sourceFixture(t)
	before := f.baseline(t)
	for _, uri := range []string{"kb://release/alpha", "kb://release/beta", "kb://release/gamma"} {
		if err := f.get(uri); err != nil {
			t.Fatalf("%s before: %v", uri, err)
		}
	}
	res := f.revoke(t, sources.RevokeRequest{SourceID: "policy", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
	if res.AffectedItems != 2 || !res.LinksComplete || res.Held || res.RetrievalDisabled {
		t.Fatalf("revocation: %+v", res)
	}
	after := f.baseline(t)
	if after.Generation != before.Generation+1 || after.Held || after.SHA != before.SHA {
		t.Fatalf("before %+v after %+v", before, after)
	}
	for _, uri := range []string{"kb://release/alpha", "kb://release/gamma"} {
		if err := f.get(uri); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("%s after revocation: %v", uri, err)
		}
	}
	if err := f.get("kb://release/beta"); err != nil {
		t.Fatalf("unrelated shareable knowledge is not served: %v", err)
	}
	if hits := f.hits(t); len(hits) != 1 || !hits["kb://release/beta"] {
		t.Fatalf("search after revocation: %v", hits)
	}
	if n := f.count(t, `SELECT count(*) FROM revocation_events WHERE workspace_id=$1 AND source_id='policy' AND links_complete AND NOT held`); n != 1 {
		t.Fatalf("revocation events = %d", n)
	}
	f.verifyAudit(t)

	// Restoring the authorised source is the current trust decision, and is
	// honored: the same release serves its items again.
	f.allow(t, "policy", time.Hour)
	if err := f.get("kb://release/alpha"); err != nil {
		t.Fatalf("after the source was re-authorised: %v", err)
	}
}

// 31-E: unknown, absent and expired permission all deny, with no revocation
// call and no cache.
func Test31EUnknownAndExpiredPermissionDeny(t *testing.T) {
	f := sourceFixture(t)
	ctx := t.Context()
	expire := func(sql string) {
		t.Helper()
		if err := f.admin.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, f.svc.Workspace)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The last successful check expires.
	expire(`UPDATE source_access_state SET expires_at=clock_timestamp()-interval '1 second' WHERE workspace_id=$1 AND source_id='policy'`)
	if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("expired check still served: %v", err)
	}
	if err := f.get("kb://release/beta"); err != nil {
		t.Fatalf("the other source was withdrawn too: %v", err)
	}
	d, err := (sources.Access{DB: f.svc.DB, Workspace: f.svc.Workspace}).Decide(ctx, sources.Ref{SourceID: "policy", Location: policyLoc})
	if err != nil || d.Allowed || d.Reason != "expired" {
		t.Fatalf("decision: %+v %v", d, err)
	}
	f.allow(t, "policy", time.Hour)
	// An operator attestation that lapsed denies without any check running.
	expire(`UPDATE source_connections SET shareable_until=clock_timestamp()-interval '1 second' WHERE workspace_id=$1 AND source_id='other'`)
	if err := f.get("kb://release/beta"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("lapsed attestation still served: %v", err)
	}
	// Shareability is configuration, never inferred: turning it off denies.
	expire(`UPDATE source_connections SET shareable_until=NULL, workspace_shareable=false WHERE workspace_id=$1 AND source_id='other'`)
	if err := f.get("kb://release/beta"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("a non-shareable source was served: %v", err)
	}
	// No state at all is a denial.
	expire(`DELETE FROM source_access_state WHERE workspace_id=$1 AND source_id='policy'`)
	if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("a source with no check was served: %v", err)
	}
	d, _ = (sources.Access{DB: f.svc.DB, Workspace: f.svc.Workspace}).Decide(ctx, sources.Ref{SourceID: "policy"})
	if d.Allowed || d.Reason != "no-check" {
		t.Fatalf("decision without state: %+v", d)
	}
}

// 31-E: a promotion that was validated before a revocation cannot install
// after it, even when the revocation commits between validation and the
// pointer compare-and-swap. A fresh evaluation of a tree that still cites the
// source is rejected with a stable reason.
func Test31ERevocationFencesStagedPromotion(t *testing.T) {
	f := sourceFixture(t)
	ctx := t.Context()
	before := f.baseline(t)
	files := f.forge.Files()
	files["gamma.md"] = strings.ReplaceAll(files["gamma.md"], "`teal`", "`blue`")
	head := f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: "31e-push"}); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f.svc.hooks.beforePromoteCAS = func() {
		once.Do(func() {
			f.revoke(t, sources.RevokeRequest{SourceID: "other", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
		})
	}
	done, err := f.svc.Process(ctx)
	if !done || !errors.Is(err, ErrStale) {
		t.Fatalf("a promotion validated before the revocation: done=%t err=%v", done, err)
	}
	f.svc.hooks.beforePromoteCAS = nil
	after := f.baseline(t)
	if after.SHA != before.SHA || after.ReleaseID != before.ReleaseID || after.Generation != before.Generation+1 {
		t.Fatalf("pointer moved or the generation did not fence: before %+v after %+v", before, after)
	}
	// The tree still cites the revoked source, so it cannot be validated now.
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: "31e-push-2"}); err != nil {
		t.Fatal(err)
	}
	done, err = f.svc.Process(ctx)
	if !done || !errors.Is(err, ErrRejected) {
		t.Fatalf("revalidation: done=%t err=%v", done, err)
	}
	var reason string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT reason FROM publication_receipts WHERE workspace_id=$1 AND git_sha=$2 AND outcome='rejected' ORDER BY created_at DESC LIMIT 1`,
			f.svc.Workspace, head).Scan(&reason)
	}); err != nil || reason != sources.GateRevoked {
		t.Fatalf("rejection reason %q %v", reason, err)
	}
	// Remediation is a reviewed removal of the item, which no longer cites it.
	files = f.forge.Files()
	delete(files, "beta.md")
	f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: "31e-push-3"}); err != nil {
		t.Fatal(err)
	}
	if done, err := f.svc.Process(ctx); !done || err != nil {
		t.Fatalf("a tree without the revoked citation: done=%t err=%v", done, err)
	}
	if err := f.get("kb://release/beta"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("removed item: %v", err)
	}
}

// 31-E: a rollback to a release that cites a revoked source is refused,
// whether the source or only one object was revoked, and the revoked items
// stay withdrawn in the release that is active.
func Test31ERollbackCannotReintroduceRevokedSources(t *testing.T) {
	ctx := t.Context()
	t.Run("source", func(t *testing.T) {
		f := sourceFixture(t)
		r0 := f.base.SHA
		cur := f.baseline(t)
		f.revoke(t, sources.RevokeRequest{SourceID: "policy", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
		after := f.baseline(t)
		_, err := f.control.Rollback(ctx, f.req(after.Generation, "incident", r0))
		if got := targetCode(t, err); got != "revalidation-source-revoked" {
			t.Fatalf("rollback code %q", got)
		}
		if now := f.baseline(t); now.SHA != cur.SHA || now.ReleaseID != cur.ReleaseID {
			t.Fatalf("a refused rollback moved the pointer: %+v", now)
		}
		if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("alpha: %v", err)
		}
	})
	t.Run("object", func(t *testing.T) {
		f := sourceFixture(t)
		r0 := f.base.SHA
		cur := f.baseline(t)
		f.revoke(t, sources.RevokeRequest{SourceID: "policy", Location: policyLoc, Kind: sources.KindPermissionChange, Reason: "object-permission-change", Actor: "source-sync", Purge: true})
		if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("object-level revocation did not withdraw alpha: %v", err)
		}
		if err := f.get("kb://release/beta"); err != nil {
			t.Fatalf("beta: %v", err)
		}
		// R0 predates the revocation and has no links. Linking it later must
		// not bring the revoked object back, so the rollback is refused.
		_, err := f.control.Rollback(ctx, f.req(f.baseline(t).Generation, "incident", r0))
		if got := targetCode(t, err); got != "revalidation-source-revoked" {
			t.Fatalf("rollback code %q", got)
		}
		if now := f.baseline(t); now.SHA != cur.SHA {
			t.Fatalf("pointer moved: %+v", now)
		}
		if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("alpha after the refused rollback: %v", err)
		}
	})
}

// An object that comes back with new content is shareable again, but an
// unlinked release installed before the revocation must not regain its old links as
// active when it is linked later by a rollback.
func Test31ERevokedObjectStaysRevokedForReleasesLinkedLater(t *testing.T) {
	f := sourceFixture(t)
	r0 := f.base.SHA
	f.revoke(t, sources.RevokeRequest{SourceID: "policy", Location: policyLoc, Kind: sources.KindPermissionChange, Reason: "object-permission-change", Actor: "source-sync", Purge: true})
	if err := f.admin.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_objects SET state='active' WHERE workspace_id=$1 AND source_id='policy'`, f.svc.Workspace)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err := f.control.Rollback(t.Context(), f.req(f.baseline(t).Generation, "incident", r0))
	if got := targetCode(t, err); got != "source-revoked" {
		t.Fatalf("rollback to an unlinked release over a revoked object: %q", got)
	}
}

func (f *controlFixture) forgetLinks(t *testing.T, releaseID string) {
	t.Helper()
	for _, sql := range []string{
		`DELETE FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2::uuid`,
		`DELETE FROM release_source_manifests WHERE workspace_id=$1 AND release_id=$2::uuid`,
	} {
		if err := f.admin.WithWorkspace(t.Context(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, f.svc.Workspace, releaseID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// 31-E: if the active release has no complete links when a source is revoked,
// the affected items cannot be identified, so the workspace is held and
// retrieval is disabled. It is never guessed, and never reconstructed from Git.
func Test31EIncompleteLinksHoldTheWorkspaceAndDisableRetrieval(t *testing.T) {
	f := sourceFixture(t)
	ctx := t.Context()
	active := f.baseline(t)
	f.forgetLinks(t, active.ReleaseID)
	// One item also cites something no registered source claims.
	if err := f.admin.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE knowledge_items SET metadata=jsonb_set(metadata,'{sources}','["https://unregistered.example/doc"]')
			WHERE workspace_id=$1 AND uri='kb://release/gamma' AND git_sha=$2`, f.svc.Workspace, active.SHA)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res := f.revoke(t, sources.RevokeRequest{SourceID: "other", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
	if res.LinksComplete || !res.Held || !res.RetrievalDisabled {
		t.Fatalf("revocation with incomplete links: %+v", res)
	}
	after := f.baseline(t)
	if !after.Held || after.Generation != active.Generation+1 {
		t.Fatalf("baseline %+v (before %+v)", after, active)
	}
	if _, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline protocol", "", 10); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("search with retrieval disabled: %v", err)
	}
	if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("get with retrieval disabled: %v", err)
	}
	st, err := f.svc.Status(ctx)
	if err != nil || !st.RetrievalUnavailable || st.Mode != "held" || st.HoldReasonCode != "source-revoked" || st.HoldActor != "source-sync" {
		t.Fatalf("status %+v %v", st, err)
	}
	if n := f.count(t, `SELECT count(*) FROM publication_control_events WHERE workspace_id=$1 AND kind='hold' AND actor='source-sync' AND reason_code='source-revoked'`); n != 1 {
		t.Fatalf("hold events = %d", n)
	}
	// The runtime role entered the hold and cannot lift it.
	err = f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, f.svc.Workspace)
		return err
	})
	if err == nil {
		t.Fatal("the runtime role lifted a source-revocation hold")
	}
	f.verifyAudit(t)
}

// 31-E: a release without a manifest is never backfilled at revocation, even
// when every item's source would resolve. The revocation fails closed: the
// workspace is held and retrieval is disabled.
func Test31EReleaseWithoutManifestFailsClosedAtRevocation(t *testing.T) {
	f := sourceFixture(t)
	active := f.baseline(t)
	f.forgetLinks(t, active.ReleaseID)
	res := f.revoke(t, sources.RevokeRequest{SourceID: "other", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
	if res.LinksComplete || !res.Held || !res.RetrievalDisabled || res.AffectedItems != 0 {
		t.Fatalf("revocation without a manifest: %+v", res)
	}
	if n := f.count(t, `SELECT count(*) FROM release_source_manifests WHERE workspace_id=$1 AND release_id=$2::uuid`, active.ReleaseID); n != 0 {
		t.Fatalf("a manifest was built at revocation: %d", n)
	}
	if n := f.count(t, `SELECT count(*) FROM knowledge_source_links WHERE workspace_id=$1 AND release_id=$2::uuid`, active.ReleaseID); n != 0 {
		t.Fatalf("links were built at revocation: %d", n)
	}
	if after := f.baseline(t); !after.Held {
		t.Fatalf("baseline %+v", after)
	}
	if err := f.get("kb://release/alpha"); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("alpha with retrieval disabled: %v", err)
	}
}

// A skill that cites a source is linked to it and gated on it like a concept:
// revoking the source withdraws the skill, and unrelated knowledge stays served.
func TestSkillCitingRevokedSourceIsWithdrawn(t *testing.T) {
	const skill = "---\nname: policy-steps\ndescription: Use when applying the pipeline protocol marker.\nsources:\n  - resource: " + policyLoc + "?revision=" +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n---\n\n# Policy steps\n\n1. Check the pipeline protocol marker.\n"
	f := sourceFixtureWith(t, map[string]string{"skills/policy-steps/SKILL.md": skill})
	const uri = "kb://release/skills/policy-steps"
	if err := f.get(uri); err != nil {
		t.Fatalf("skill before revocation: %v", err)
	}
	links, err := f.store().LinksFor(t.Context(), f.baseline(t).ReleaseID, uri)
	if err != nil || len(links) != 1 || links[0].SourceID != "policy" || links[0].Location != policyLoc {
		t.Fatalf("skill links %+v %v", links, err)
	}
	f.revoke(t, sources.RevokeRequest{SourceID: "policy", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
	if err := f.get(uri); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("skill citing a revoked source is still served: %v", err)
	}
	if err := f.get("kb://release/beta"); err != nil {
		t.Fatalf("unrelated knowledge: %v", err)
	}
	// A new candidate whose skill cites the revoked source is refused.
	files := f.forge.Files()
	files["skills/policy-steps/SKILL.md"] = strings.Replace(skill, "1. Check", "1. Verify", 1)
	if _, err := f.svc.EvaluateCandidate(t.Context(), "", f.baseline(t).SHA, files); !errors.Is(err, ErrRejected) {
		t.Fatalf("a skill citing a revoked source passed the gate: %v", err)
	}
}

// A skill that cites a source with no registered evidence is refused at the
// gate, as a concept would be.
func TestSkillCitingUnknownSourceIsRejected(t *testing.T) {
	f := newControlFixture(t)
	files := f.forge.Files()
	files["skills/stray/SKILL.md"] = "---\nname: stray\ndescription: Use when testing.\nsources:\n  - https://unregistered.example/doc\n---\n\n# Stray\n\n1. Do it.\n"
	receipt, err := f.svc.EvaluateCandidate(t.Context(), "", f.base.SHA, files)
	if !errors.Is(err, ErrRejected) || receipt.Reason != "source-access" {
		t.Fatalf("reason %q err %v", receipt.Reason, err)
	}
}
