package sources_test

import (
	"errors"
	"time"

	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// 31-D: an oversized body, a credential in a document and a binary file are
// rejected, never stored, and never stop the other files of the same scan.
func Test31DMaliciousContentIsRejectedAndDoesNotBlockTheScan(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(7)
	f.commit(a, map[string]string{
		"docs/ok.md":     "plain guidance\n",
		"docs/leak.md":   "password = hunter2hunter2 and AKIAABCDEFGHIJKLMNOP\n",
		"docs/binary.md": "text\x00binary",
		"docs/big.md":    "small on disk, large on the wire",
	})
	f.oversize["docs/big.md"] = true
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	res := mustSync(t, s, "kb")
	if res.Outcome != "complete" || res.Snapshots != 1 || res.Rejected != 3 {
		t.Fatalf("scan: %+v", res)
	}
	for _, path := range []string{"leak", "binary", "big"} {
		if got := r.snapshots(loc + "docs/" + path + ".md"); len(got) != 0 {
			t.Fatalf("rejected content %s was stored: %+v", path, got)
		}
	}
	for _, c := range r.changes("kb") {
		if c.State == "rejected" && (c.Reject != "content-policy" || c.Digest != "") {
			t.Fatalf("rejected change: %+v", c)
		}
	}
	// The credential text itself is nowhere in the database.
	for _, table := range []string{"source_snapshots", "source_changes", "source_objects", "audit_events", "source_sync_runs", "source_checkpoints"} {
		if n := r.count(`SELECT count(*) FROM ` + table + ` t WHERE workspace_id=$1 AND (t::text LIKE '%hunter2%' OR t::text LIKE '%AKIAABCDEFGH%')`); n != 0 {
			t.Fatalf("%s holds the rejected credential", table)
		}
	}
	// Each rejection is audited by count, with no content.
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='source-sync' AND (details->>'rejected')::int=3`); n != 1 {
		t.Fatalf("sync audit records = %d", n)
	}
}

// A configured credential that is unset fails the run before any provider
// request instead of calling the provider without it. A malformed reference
// is an error, never an empty token. An empty reference is "no credential".
func TestMissingCredentialFailsClosed(t *testing.T) {
	if tok, err := sources.Credential("", nil); err != nil || tok != "" {
		t.Fatalf("empty reference: %q %v", tok, err)
	}
	lookup := func(k string) string { return map[string]string{"T": "v", "AKF_OAUTH_N": "o"}[k] }
	for ref, want := range map[string]string{"env:T": "v", "oauth:N": "o"} {
		if tok, err := sources.Credential(ref, lookup); err != nil || tok != want {
			t.Fatalf("%s: %q %v", ref, tok, err)
		}
	}
	for _, ref := range []string{"env:UNSET", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "file:/run/secrets/t"} {
		if tok, err := sources.Credential(ref, lookup); err == nil || tok != "" {
			t.Fatalf("%s resolved: %q", ref, tok)
		} else if strings.Contains(err.Error(), "ghp_") {
			t.Fatalf("error repeats the rejected value: %v", err)
		}
	}

	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	src := trackedGitHub(f, "kb")
	src.CredentialRef = "env:UNSET_TOKEN"
	res := mustSync(t, r.syncer([]config.Source{src}), "kb")
	if res.Outcome != "failed" || res.Code != "credential-unavailable" {
		t.Fatalf("unset credential: %+v", res)
	}
	if got := f.seenTokens(); len(got) != 0 {
		t.Fatalf("the provider was called without its credential: %v", got)
	}
}

// 31-D: invalid credentials fail the source with a stable code. They are not
// a revocation, are not retried as an outage and leave no content behind.
func Test31DInvalidCredentialsFailClosedWithoutRevoking(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	f.setRepoStatus(401)
	res := mustSync(t, s, "kb")
	if res.Outcome != "failed" || res.Code != "unauthorized" {
		t.Fatalf("invalid credential: %+v", res)
	}
	if n := r.count(`SELECT count(*) FROM revocation_events WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("a refused credential revoked the source (%d events)", n)
	}
	for _, tok := range f.seenTokens() {
		if tok != "Bearer sentinel-token-value" {
			t.Fatalf("token header = %q", tok)
		}
	}
	if n := r.count(`SELECT count(*) FROM source_checkpoints c WHERE workspace_id=$1 AND last_error_code='unauthorized'`); n != 1 {
		t.Fatalf("the failure was not recorded")
	}
}

// 31-D: the request budget is durable and reserved before the request.
func Test31DRequestBudgetStopsTheNextCall(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	src := trackedGitHub(f, "kb")
	src.MaxRequests = 1
	s := r.syncer([]config.Source{src})
	res := mustSync(t, s, "kb")
	if res.Code != "budget-exhausted" || res.Outcome == "complete" || res.Requests != 1 {
		t.Fatalf("budget of one: %+v", res)
	}
	if n := f.requestCount(); n != 1 {
		t.Fatalf("%d HTTP requests with a budget of one", n)
	}
	if n := r.count(`SELECT requests_used FROM source_sync_runs WHERE workspace_id=$1 ORDER BY started_at DESC LIMIT 1`); n != 1 {
		t.Fatalf("durable requests_used = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM source_snapshots WHERE workspace_id=$1`); n != 0 {
		t.Fatalf("%d snapshots stored with no budget to fetch them", n)
	}
	// The database refuses to record more than the limit, whatever the code does.
	err := r.app.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_sync_runs SET requests_used=request_limit+1 WHERE workspace_id=$1`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("the ledger accepted more requests than its limit")
	}
}

// 31-D: a loopback fixture host is refused outside a dev fixture, with no
// request, and an unlisted host is refused too.
func Test31DUnsafeHostsAreRefusedBeforeAnyRequest(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	prod := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	prod.AllowLoopback = false
	res := mustSync(t, prod, "kb")
	if res.Outcome == "complete" || res.Code != "not-allowlisted" {
		t.Fatalf("production syncer reached a loopback host: %+v", res)
	}
	unlisted := trackedGitHub(f, "other")
	unlisted.AllowHosts = []string{"api.github.com"}
	res = mustSync(t, r.syncer([]config.Source{unlisted}), "other")
	if res.Outcome == "complete" || res.Code != "not-allowlisted" {
		t.Fatalf("unlisted host: %+v", res)
	}
	if n := f.requestCount(); n != 0 {
		t.Fatalf("%d requests reached a host that policy refuses", n)
	}
	creds := trackedGitHub(f, "creds")
	creds.BaseURL = "https://user:pw@api.github.com"
	if err := creds.Validate(); err == nil {
		t.Fatal("a base_url with credentials validated")
	}
}

// 31-C: the same version fetched again with another digest is rejected and
// never overwrites the stored row.
func Test31CSameVersionDifferentDigestIsRejected(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{"docs/a.md": "served now\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	if _, err := s.Reconcile(t.Context(), s.Sources); err != nil {
		t.Fatal(err)
	}
	// An earlier row for the same version, with other bytes. Retention has
	// emptied its body, so the sync has to fetch the version again.
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		if _, err := sources.EvidenceSnapshotTx(ctx, tx, r.ws, sources.EvidenceInput{SourceID: "kb", Location: loc + "docs/a.md", Revision: a,
			Digest: "sha256:other", Classification: "contract", Content: "stored earlier\n"}); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET content='' WHERE workspace_id=$1`, r.ws)
		return err
	})
	res, err := s.SyncSource(t.Context(), "kb", "test")
	if err != nil || res.Rejected != 1 || res.Snapshots != 0 {
		t.Fatalf("sync over a conflicting version: %+v %v", res, err)
	}
	got := r.snapshots(loc + "docs/a.md")
	if len(got) != 1 || got[0].Content != "" || got[0].Digest != "sha256:other" {
		t.Fatalf("the stored version was changed: %+v", got)
	}
	if n := r.count(`SELECT count(*) FROM source_changes WHERE workspace_id=$1 AND reject_code='version-conflict'`); n != 1 {
		t.Fatalf("conflicts recorded = %d", n)
	}
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='source-version-conflict'`); n != 1 {
		t.Fatalf("conflict audit records = %d", n)
	}
	// The database refuses a direct rewrite too.
	err = r.app.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET digest='sha256:forged' WHERE workspace_id=$1`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("the database accepted a rewrite of a stored version")
	}
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := sources.EvidenceSnapshotTx(ctx, tx, r.ws, sources.EvidenceInput{SourceID: "kb", Location: loc + "docs/z.md", Revision: a,
			Digest: "sha256:z", Classification: "contract", Content: "z body\n"})
		return err
	})
	err = r.app.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET content='rewritten' WHERE workspace_id=$1 AND location=$2`, r.ws, loc+"docs/z.md")
		return err
	})
	if err == nil {
		t.Fatal("the database accepted a rewrite of a stored body")
	}
}

// 31-F: two workspaces with the same source id share nothing.
func Test31FWorkspacesAreIsolated(t *testing.T) {
	a := newRig(t)
	b := a.workspace("src-other-" + strings.ToLower(strings.ReplaceAll(a.ws[4:], "-", ""))[:12])
	fa, fb := newFakeGitHub(t), newFakeGitHub(t)
	fb.repo = "other-docs"
	fa.commit(sha(1), map[string]string{"docs/a.md": "alpha in A\n"})
	fa.point("main", sha(1))
	fb.commit(sha(2), map[string]string{"docs/a.md": "alpha in B\n"})
	fb.point("main", sha(2))
	sa := a.syncer([]config.Source{trackedGitHub(fa, "kb")})
	sb := b.syncer([]config.Source{trackedGitHub(fb, "kb")})
	mustSync(t, sa, "kb")
	mustSync(t, sb, "kb")

	if got := b.snapshots(""); len(got) != 1 || got[0].Content != "alpha in B\n" {
		t.Fatalf("workspace B sees %+v", got)
	}
	// Unscoped queries under B's context only ever return B's rows.
	for _, table := range []string{"source_connections", "source_snapshots", "source_changes", "source_objects", "source_checkpoints", "source_access_state", "source_sync_runs"} {
		var total, own int
		b.tx(func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE workspace_id=$1) FROM `+table, b.ws).Scan(&total, &own); err != nil {
				return err
			}
			return nil
		})
		if total != own || total == 0 {
			t.Fatalf("%s: %d rows visible to B, %d are B's", table, total, own)
		}
	}
	// A's decision is invisible to B, and revoking in A leaves B alone.
	if d, err := (sources.Access{DB: b.app, Workspace: b.ws}).Decide(t.Context(), sources.Ref{SourceID: "kb"}); err != nil || !d.Allowed {
		t.Fatalf("B's own decision: %+v %v", d, err)
	}
	if _, err := a.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "kb", Kind: sources.KindOperator, Reason: "test", Actor: "ops-1", Purge: true}); err != nil {
		t.Fatal(err)
	}
	if d, _ := (sources.Access{DB: a.app, Workspace: a.ws}).Decide(t.Context(), sources.Ref{SourceID: "kb"}); d.Allowed {
		t.Fatal("A is still allowed after its revocation")
	}
	if d, _ := (sources.Access{DB: b.app, Workspace: b.ws}).Decide(t.Context(), sources.Ref{SourceID: "kb"}); !d.Allowed {
		t.Fatal("revoking in A withdrew B")
	}
	if got := b.snapshots(""); len(got) != 1 || got[0].Content == "" {
		t.Fatalf("revoking in A purged B's body: %+v", got)
	}
	// A resource of A does not resolve in B, and B cannot revoke A's source.
	reason, err := b.store().Gate(t.Context(), []string{"github://acme/docs/docs/a.md"})
	if err != nil || reason != sources.GateUnregistered {
		t.Fatalf("A's resource in B: %q %v", reason, err)
	}
	if _, err := b.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "ghost", Kind: sources.KindOperator, Reason: "test", Actor: "ops"}); err == nil {
		t.Fatal("revoked an unregistered source")
	}
}

// 31-F: the source scope is enforced by the connector, not trusted from
// provider data: out-of-scope paths, other channels and foreign parents are
// never fetched.
func Test31FScopeIsEnforcedByTheConnector(t *testing.T) {
	r := newRig(t)
	f := newFakeNotion(t)
	f.put("root-1", "", "2026-11-01T00:00:00Z", "root")
	f.put("stranger", "someone-else", "2026-11-01T00:00:00Z", "not under the root")
	src := trackedNotion(f, "wiki", "root-1")
	s := r.syncer([]config.Source{src})
	mustSync(t, s, "wiki")
	connector, err := sources.NewConnector(src, sources.FactoryOptions{AllowLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Fetch(t.Context(), ingestionRef("wiki", "notion://stranger", "2026-11-01T00:00:00Z")); err == nil {
		t.Fatal("fetched a page outside the allowlisted roots")
	}
	if _, err := connector.Fetch(t.Context(), ingestionRef("wiki", "notion://../etc", "x")); err == nil {
		t.Fatal("fetched a malformed location")
	}
	if got := r.snapshots("notion://stranger"); len(got) != 0 {
		t.Fatalf("stored an out-of-scope page: %+v", got)
	}
	if n := f.hitCount("page:stranger"); n != 1 {
		// One read to learn the parent, and the content is refused.
		t.Fatalf("stranger page reads = %d", n)
	}

	g := newFakeSlack(t)
	slackSrc := trackedSlack(g, "chat")
	slackConn, err := sources.NewConnector(slackSrc, sources.FactoryOptions{AllowLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slackConn.Fetch(t.Context(), ingestionRef("chat", "slack://C999/1700000001.000100", "1700000001.000100")); err == nil {
		t.Fatal("fetched a message from another channel")
	}
}

// 31-F: the credential and the sentinel never reach any stored column, audit
// detail, result or error.
func Test31FCredentialNeverPersisted(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	f.commit(sha(1), map[string]string{"docs/a.md": "alpha\n"})
	f.point("main", sha(1))
	src := trackedGitHub(f, "kb")
	s := r.syncer([]config.Source{src})
	res := mustSync(t, s, "kb")
	if len(f.seenTokens()) == 0 || f.seenTokens()[0] != "Bearer sentinel-token-value" {
		t.Fatalf("the credential was not sent: %v", f.seenTokens())
	}
	for _, table := range []string{"source_connections", "source_snapshots", "source_changes", "source_objects", "source_checkpoints", "source_access_state",
		"source_sync_runs", "revocation_events", "audit_events"} {
		if n := r.count(`SELECT count(*) FROM ` + table + ` t WHERE workspace_id=$1 AND t::text LIKE '%sentinel-token-value%'`); n != 0 {
			t.Fatalf("%s holds the credential", table)
		}
	}
	if n := r.count(`SELECT count(*) FROM source_connections WHERE workspace_id=$1 AND credential_ref='env:TEST_TOKEN'`); n != 1 {
		t.Fatalf("only the reference should be stored: %d", n)
	}
	if res.Code != "" {
		t.Fatalf("unexpected code %q", res.Code)
	}
	// A credential_ref that is not an env reference is refused at load and by the database.
	bad := src
	bad.CredentialRef = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	if err := bad.Validate(); err == nil {
		t.Fatal("a literal credential validated as a reference")
	}
	err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_connections SET credential_ref='ghp_abcdefghijklmnopqrstuvwxyz0123456789' WHERE workspace_id=$1`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("the database stored a literal credential")
	}
}

// A first provider denial stops serving but keeps the evidence. Only a denial
// that a later sync observes again purges the retained bodies.
func TestFirstProviderDenialRevokesWithoutPurge(t *testing.T) {
	r := newRig(t)
	f := newFakeSlack(t)
	f.add(slackMessage{TS: "1700000001.000100", Text: "keep me"})
	s := r.syncer([]config.Source{trackedSlack(f, "chat")})
	mustSync(t, s, "chat")
	f.infoError = "channel_not_found"
	res, err := s.SyncSource(t.Context(), "chat", "test")
	if err != nil || res.Outcome != "revoked" {
		t.Fatalf("first denial: %+v %v", res, err)
	}
	if got := r.snapshots("slack://C1/1700000001.000100"); len(got) != 1 || got[0].Content != "keep me" || got[0].Purged {
		t.Fatalf("first denial purged: %+v", got)
	}
	if n := r.count(`SELECT count(*) FROM source_access_state WHERE workspace_id=$1 AND state='deny' AND reason_code='provider-denied'`); n != 1 {
		t.Fatalf("source not denied: %d", n)
	}
	res, err = s.SyncSource(t.Context(), "chat", "test")
	if err != nil || res.Outcome != "revoked" {
		t.Fatalf("second denial: %+v %v", res, err)
	}
	if got := r.snapshots("slack://C1/1700000001.000100"); len(got) != 1 || got[0].Content != "" || !got[0].Purged {
		t.Fatalf("persistent denial did not purge: %+v", got)
	}
}

// 31-F: a confirmed deletion purges retained bodies, keeps a receipt and
// leaves an audit trail whose hash chain verifies.
func Test31FDeletionPurgeAndAuditProof(t *testing.T) {
	r := newRig(t)
	f := newFakeSlack(t)
	f.add(slackMessage{TS: "1700000001.000100", Text: "keep me"})
	f.add(slackMessage{TS: "1700000002.000100", Text: "delete me"})
	s := r.syncer([]config.Source{trackedSlack(f, "chat")})
	mustSync(t, s, "chat")
	f.tombstone("1700000002.000100")
	res, err := s.SyncSource(t.Context(), "chat", "test")
	if err != nil || res.Tombstones != 1 {
		t.Fatalf("deletion scan: %+v %v", res, err)
	}
	for _, sn := range r.snapshots("slack://C1/1700000002.000100") {
		if sn.Content != "" || !sn.Purged || sn.Digest == "" {
			t.Fatalf("purge left %+v", sn)
		}
	}
	if got := r.snapshots("slack://C1/1700000001.000100"); len(got) != 1 || got[0].Content != "keep me" {
		t.Fatalf("an unrelated message was purged: %+v", got)
	}
	var purged int
	var obj string
	r.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT purged_snapshots, location FROM revocation_events WHERE workspace_id=$1 AND kind='deleted'`, r.ws).Scan(&purged, &obj)
	})
	if purged != 1 || obj != "slack://C1/1700000002.000100" {
		t.Fatalf("revocation event: purged=%d object=%q", purged, obj)
	}
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='source-revoked' AND details->>'reason'='object-deleted'`); n != 1 {
		t.Fatalf("audit proof = %d records", n)
	}
	r.tx(func(ctx context.Context, tx pgx.Tx) error { return audit.Verify(ctx, tx, r.ws) })
	// A purged body cannot be restored, even by a later fetch of the same version.
	err = r.app.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET content='back' WHERE workspace_id=$1 AND location='slack://C1/1700000002.000100'`, r.ws)
		return err
	})
	if err == nil {
		t.Fatal("a purged body was restored")
	}
}

// 31-F: retention removes the bodies of superseded versions with the workspace
// retention window and keeps the digest receipts. The current version of a live
// object stays whole however old it is, because the release gate reads it.
func Test31FRetentionRemovesBodiesAndKeepsReceipts(t *testing.T) {
	r := newRig(t)
	f := newFakeGitHub(t)
	a := sha(1)
	f.commit(a, map[string]string{"docs/a.md": "retained for a while\n"})
	f.point("main", a)
	s := r.syncer([]config.Source{trackedGitHub(f, "kb")})
	mustSync(t, s, "kb")
	b := sha(2)
	f.commit(b, map[string]string{"docs/a.md": "the current text\n"})
	f.point("main", b)
	mustSync(t, s, "kb")
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE source_snapshots SET observed_at = now() - interval '90 days' WHERE workspace_id=$1`, r.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.app.EnforceRetention(t.Context(), r.ws, postgres.RetentionOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := r.snapshots(""); len(got) != 1 || got[0].Content != "the current text\n" {
		t.Fatalf("only the current body should outlive retention: %+v", got)
	}
	changes := r.changes("kb")
	if len(changes) != 2 || changes[0].Digest == "" {
		t.Fatalf("the digest receipt did not outlive the body: %+v", changes)
	}
	if got := r.objectState("kb", loc+"docs/a.md"); got != "active" {
		t.Fatalf("object = %q", got)
	}
	before := f.fetchCount("docs/a.md", a)
	if res, err := s.SyncSource(t.Context(), "kb", "test"); err != nil || res.Snapshots != 0 || f.fetchCount("docs/a.md", a) != before {
		t.Fatalf("an expired body was fetched again: %+v %v", res, err)
	}
}

// An operator's whole-source revocation survives later syncs that the
// provider still grants. Only an explicit operator restore clears it, and the
// restore does not allow the source by itself: the next successful check does.
func TestOperatorRevocationSurvivesSync(t *testing.T) {
	r := newRig(t)
	f := newFakeSlack(t)
	f.add(slackMessage{TS: "1700000001.000100", Text: "keep me"})
	s := r.syncer([]config.Source{trackedSlack(f, "chat")})
	mustSync(t, s, "chat")
	allowed := func() bool {
		d, err := (sources.Access{DB: r.app, Workspace: r.ws}).Decide(t.Context(), sources.Ref{SourceID: "chat", Location: "slack://C1/1700000001.000100"})
		if err != nil {
			t.Fatal(err)
		}
		return d.Allowed
	}
	if !allowed() {
		t.Fatal("precondition: source not allowed after sync")
	}
	if _, err := r.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "chat", Kind: sources.KindOperator, Reason: "provider-denied", Actor: "ops"}); err == nil {
		t.Fatal("an operator revocation took a reason reserved for automatic ones")
	}
	if _, err := r.store().Revoke(t.Context(), sources.RevokeRequest{SourceID: "chat", Kind: sources.KindOperator, Reason: "operator-revoked", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncSource(t.Context(), "chat", "test")
	if err != nil || res.Outcome != "revoked" || res.Code != "operator-revoked" {
		t.Fatalf("sync after operator revoke: %+v %v", res, err)
	}
	if allowed() {
		t.Fatal("a sync lifted the operator's revocation")
	}
	if n := r.count(`SELECT count(*) FROM source_access_state WHERE workspace_id=$1 AND state='deny' AND reason_code='operator-revoked'`); n != 1 {
		t.Fatalf("operator deny row changed: %d", n)
	}
	// SetAllowTx refuses directly as well.
	err = r.app.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return sources.SetAllowTx(ctx, tx, r.ws, "chat", "provider", "ok", time.Now(), time.Now().Add(time.Hour))
	})
	if !errors.Is(err, sources.ErrOperatorRevoked) {
		t.Fatalf("SetAllowTx over an operator deny = %v", err)
	}
	// Restore makes the state unknown, which still denies, until a sync proves access.
	if err := r.store().Restore(t.Context(), sources.RestoreRequest{SourceID: "chat", Reason: "reviewed", Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	if allowed() {
		t.Fatal("restore allowed the source without a check")
	}
	if err := r.store().Restore(t.Context(), sources.RestoreRequest{SourceID: "chat", Reason: "reviewed", Actor: "ops"}); !errors.Is(err, sources.ErrNotOperatorRevoked) {
		t.Fatalf("second restore = %v", err)
	}
	mustSync(t, s, "chat")
	if !allowed() {
		t.Fatal("sync after restore did not allow the source")
	}
	if n := r.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='source-restored'`); n != 1 {
		t.Fatalf("restore audit records = %d", n)
	}
	// A provider denial is not operator-held: a later grant lifts it.
	f.infoError = "channel_not_found"
	if res, err := s.SyncSource(t.Context(), "chat", "test"); err != nil || res.Outcome != "revoked" {
		t.Fatalf("provider denial: %+v %v", res, err)
	}
	if err := r.store().Restore(t.Context(), sources.RestoreRequest{SourceID: "chat", Reason: "reviewed", Actor: "ops"}); !errors.Is(err, sources.ErrNotOperatorRevoked) {
		t.Fatalf("restore of a provider denial = %v", err)
	}
	f.infoError = ""
	mustSync(t, s, "chat")
	if !allowed() {
		t.Fatal("a provider grant did not lift a provider denial")
	}
}
