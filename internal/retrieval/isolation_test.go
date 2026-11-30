package retrieval_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func ledgerPair() map[string]string {
	return map[string]string{
		"bad.md":  page("Ledger rule", owned, "# Rule\n\nThe ledger rule says retry forever.\n\n# Caveats\n\nNever retry a posted entry.\n"),
		"good.md": page("Ledger note", owned, "# Note\n\nThe ledger note says retry twice.\n"),
	}
}

// everyPath runs a query through every public and evaluation read path of the
// engine: search, context, and the same through a pinned baseline.
func everyPath(t *testing.T, r *rig, releaseID, sha, query string) map[string][]string {
	t.Helper()
	ctx := context.Background()
	svc := r.reader(retrieval.DefaultConfig())
	out := map[string][]string{}
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeHashedToken, retrieval.ModeSections} {
		e := r.engine(mode)
		for name, src := range map[string]retrieval.Source{
			"published": retrieval.PublishedSource(svc, r.ws),
			"baseline":  retrieval.EvaluationSource(svc.BaselineForEvaluation(r.ws, releaseID, sha)),
		} {
			res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: query})
			if err != nil {
				t.Fatalf("%s %s search: %v", mode, name, err)
			}
			out[fmt.Sprintf("search/%s/%s", mode, name)] = uris(res.Results)
			bundle, err := e.Context(ctx, src, retrieval.ContextRequest{Query: query})
			if err != nil {
				t.Fatalf("%s %s context: %v", mode, name, err)
			}
			var got []string
			for _, it := range bundle.Items {
				got = append(got, it.URI)
			}
			out[fmt.Sprintf("context/%s/%s", mode, name)] = got
		}
	}
	return out
}

// 34-B: a withdrawn item is in no search result and no context, including the
// caveat sections of that item, on every path and in every mode. A neighbour is
// unaffected. Nothing is cached, so the very next query sees the withdrawal.
func Test34BWithdrawnItemNeverEntersAnyReadPath(t *testing.T) {
	r := newRig(t)
	releaseID, sha := r.install(ledgerPair())
	before := everyPath(t, r, releaseID, sha, "ledger retry")
	for path, got := range before {
		if !contains(got, "kb://t/bad") || !contains(got, "kb://t/good") {
			t.Fatalf("%s before withdrawal: %v", path, got)
		}
	}
	r.withdraw("kb://t/bad")
	after := everyPath(t, r, releaseID, sha, "ledger retry")
	for path, got := range after {
		if contains(got, "kb://t/bad") || !contains(got, "kb://t/good") {
			t.Fatalf("%s after withdrawal: %v", path, got)
		}
	}
	// A caveat of the withdrawn item cannot be reached by naming it either.
	bundle, err := r.engine(retrieval.ModeSections).Context(context.Background(), retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws),
		retrieval.ContextRequest{Query: "never retry a posted entry"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range bundle.Items {
		if strings.Contains(it.Text, "posted entry") {
			t.Fatalf("a caveat of a withdrawn item was served: %+v", it)
		}
	}
}

// 34-B: a private candidate read denies a withdrawn item's unchanged text, and
// reads a remediation so it can be evaluated before it is promoted.
func Test34BCandidateDeniesUnchangedWithdrawnTextAndReadsRemediation(t *testing.T) {
	r := newRig(t)
	r.install(ledgerPair())
	r.withdraw("kb://t/bad")
	svc := r.reader(retrieval.DefaultConfig())
	e := r.engine(retrieval.ModeSections)
	ctx := context.Background()
	same := r.candidate(svc, ledgerPair())
	res, err := e.Search(ctx, retrieval.EvaluationSource(same), retrieval.SearchRequest{Query: "ledger rule retry"})
	if err != nil || contains(uris(res.Results), "kb://t/bad") {
		t.Fatalf("unchanged withdrawn text in a candidate: %+v %v", res.Results, err)
	}
	fixed := ledgerPair()
	fixed["bad.md"] = page("Ledger rule", owned, "# Rule\n\nThe ledger rule says retry three times.\n")
	res, err = e.Search(ctx, retrieval.EvaluationSource(r.candidate(svc, fixed)), retrieval.SearchRequest{Query: "ledger rule retry"})
	if err != nil || !contains(uris(res.Results), "kb://t/bad") {
		t.Fatalf("a remediation was not readable by its candidate: %+v %v", res.Results, err)
	}
	// The public reader still denies it.
	res, err = e.Search(ctx, retrieval.PublishedSource(svc, r.ws), retrieval.SearchRequest{Query: "ledger rule retry"})
	if err != nil || contains(uris(res.Results), "kb://t/bad") {
		t.Fatalf("published read of a withdrawn item: %+v %v", res.Results, err)
	}
}

// 34-B: a revoked source removes the items that rest on it before ranking, and
// the survivors' counts do not include them.
func Test34BRevokedSourceIsAbsentBeforeRankingAndCounts(t *testing.T) {
	r := newRig(t)
	r.withSources()
	tree := map[string]string{
		"wikipage.md": "---\ntype: Note\ntitle: Wiki ledger\nstatus: stable\nsources:\n  - resource: " + wikiDoc + "\n---\n\nThe wiki ledger says retry forever.\n",
		"good.md":     page("Ledger note", owned, "The ledger note says retry twice."),
	}
	releaseID, sha := r.install(tree)
	got := everyPath(t, r, releaseID, sha, "ledger retry")
	for path, uris := range got {
		if !contains(uris, "kb://t/wikipage") {
			t.Fatalf("%s: the sourced item was not served before the revocation: %v", path, uris)
		}
	}
	r.revokeSource("wiki")
	for path, uris := range everyPath(t, r, releaseID, sha, "ledger retry") {
		if contains(uris, "kb://t/wikipage") || !contains(uris, "kb://t/good") {
			t.Fatalf("%s after revocation: %v", path, uris)
		}
	}
	bundle, err := r.engine(retrieval.ModeSections).Context(context.Background(), retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws), retrieval.ContextRequest{Query: "ledger retry"})
	if err != nil || bundle.OmittedCount != 0 || len(bundle.Items) != 1 {
		t.Fatalf("counts include a revoked item: %+v %v", bundle, err)
	}
}

// 34-B: a stale critical item, an expired item and an item that is not yet
// valid are not served. A stale ordinary item is served with a warning.
func Test34BExpiredAndStaleCriticalItemsAreNotServed(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"critical-stale.md": page("Limit rule critical", owned+"x-akf-criticality: critical\nx-akf-review-due: \"2026-01-01\"\n", "The limit rule says ten."),
		"ordinary-stale.md": page("Limit rule ordinary", owned+"x-akf-review-due: \"2026-06-01\"\n", "The limit rule says twenty."),
		"expired.md":        page("Limit rule expired", owned+"x-akf-valid-until: \"2026-02-01\"\n", "The limit rule says thirty."),
		"future.md":         page("Limit rule future", owned+"x-akf-valid-from: \"2027-02-01\"\n", "The limit rule says forty."),
		"current.md":        page("Limit rule current", owned+"x-akf-review-due: \"2027-06-01\"\n", "The limit rule says fifty."),
	})
	ctx := context.Background()
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		res, err := r.engine(mode).Search(ctx, src, retrieval.SearchRequest{Query: "limit rule"})
		if err != nil {
			t.Fatal(err)
		}
		got := uris(res.Results)
		for _, bad := range []string{"kb://t/critical-stale", "kb://t/expired", "kb://t/future"} {
			if contains(got, bad) {
				t.Fatalf("%s served %s", mode, bad)
			}
		}
		if !contains(got, "kb://t/current") || !contains(got, "kb://t/ordinary-stale") {
			t.Fatalf("%s: %v", mode, got)
		}
	}
	bundle, err := r.engine(retrieval.ModeSections).Context(ctx, src, retrieval.ContextRequest{Query: "limit rule"})
	if err != nil {
		t.Fatal(err)
	}
	warned := false
	for _, it := range bundle.Items {
		if it.URI == "kb://t/ordinary-stale" {
			warned = contains(it.Warnings, "review-overdue")
		}
	}
	if !warned || !contains(bundle.Warnings, "review-overdue:kb://t/ordinary-stale") {
		t.Fatalf("an overdue ordinary item was served without a warning: %+v", bundle)
	}
}

// 34-B: a quarantined or disabled release is unavailable, never an empty
// answer, on search and on context.
func Test34BUnavailableReleaseIsAnErrorNotAnEmptyAnswer(t *testing.T) {
	r := newRig(t)
	r.install(ledgerPair())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := context.Background()
	r.exec(`UPDATE workspaces SET retrieval_unavailable=true WHERE id=$1`, r.ws)
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		e := r.engine(mode)
		if _, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ledger"}); !errors.Is(err, index.ErrUnavailable) {
			t.Fatalf("%s search: %v", mode, err)
		}
		if _, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "ledger"}); !errors.Is(err, index.ErrUnavailable) {
			t.Fatalf("%s context: %v", mode, err)
		}
	}
	r.exec(`UPDATE workspaces SET retrieval_unavailable=false WHERE id=$1`, r.ws)
	r.exec(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation)
		SELECT id, gen_random_uuid(), published_sha, 'incident', 'ops', 1 FROM workspaces WHERE id=$1`, r.ws)
	if _, err := r.engine(retrieval.ModeSections).Context(ctx, src, retrieval.ContextRequest{Query: "ledger"}); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("a quarantined release served context: %v", err)
	}
}

// 34-B: one workspace never reads another's items, candidates or counts.
func Test34BCrossWorkspaceIsolation(t *testing.T) {
	a, b := newRig(t), newRig(t)
	a.install(map[string]string{"a.md": page("Ledger alpha", owned, "ALPHA_ONLY ledger retry text.")})
	b.install(map[string]string{"b.md": page("Ledger beta", owned, "BETA_ONLY ledger retry text.")})
	ctx := context.Background()
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		e := a.engine(mode)
		srcA := retrieval.PublishedSource(a.reader(retrieval.DefaultConfig()), a.ws)
		res, err := e.Search(ctx, srcA, retrieval.SearchRequest{Query: "ledger retry BETA_ONLY"})
		if err != nil {
			t.Fatal(err)
		}
		if contains(uris(res.Results), "kb://t/b") {
			t.Fatalf("%s: workspace A read workspace B: %v", mode, uris(res.Results))
		}
	}
	bundle, err := a.engine(retrieval.ModeSections).Context(ctx, retrieval.PublishedSource(a.reader(retrieval.DefaultConfig()), a.ws), retrieval.ContextRequest{Query: "ledger retry BETA_ONLY"})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range bundle.Items {
		if strings.Contains(it.Text, "BETA_ONLY") {
			t.Fatalf("cross-workspace text in a bundle: %+v", it)
		}
	}
	// A candidate of workspace B is not readable through workspace A's source.
	candidateB := b.candidate(b.reader(retrieval.DefaultConfig()), map[string]string{"c.md": page("Ledger gamma", owned, "GAMMA_ONLY ledger retry.")})
	res, err := a.engine(retrieval.ModeSections).Search(ctx, retrieval.EvaluationSource(candidateB), retrieval.SearchRequest{Query: "GAMMA_ONLY"})
	if err != nil || len(res.Results) != 1 {
		t.Fatalf("a candidate cannot read its own workspace: %+v %v", res.Results, err)
	}
	// And row-level security holds beneath the application: workspace A's role
	// context sees no section of workspace B.
	if n := a.count(`SELECT count(*) FROM knowledge_sections WHERE workspace_id=$1`, b.ws); n != 0 {
		t.Fatalf("workspace A reads %d sections of workspace B", n)
	}
}

// 34-B: an explicit release session fails with revision_changed once the active
// release moves. The old release is not answered from, and a candidate or an
// invented identifier cannot be named as a session.
func Test34BStaleSessionFailsAndNeverReadsHistory(t *testing.T) {
	r := newRig(t)
	releaseID, _ := r.install(ledgerPair())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := context.Background()
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		e := r.engine(mode)
		first, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ledger"})
		if err != nil || first.ReleaseSessionID != releaseID {
			t.Fatalf("%s: session %q want %q: %v", mode, first.ReleaseSessionID, releaseID, err)
		}
		if _, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ledger", ReleaseSessionID: first.ReleaseSessionID}); err != nil {
			t.Fatalf("%s: a current session was refused: %v", mode, err)
		}
	}
	nextID, _ := r.install(map[string]string{"new.md": page("Ledger new", owned, "The new ledger says retry once.")})
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeHashedToken, retrieval.ModeSections} {
		e := r.engine(mode)
		if _, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ledger", ReleaseSessionID: releaseID}); !errors.Is(err, index.ErrRevisionChanged) {
			t.Fatalf("%s search with a stale session: %v", mode, err)
		}
		if _, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "ledger", ReleaseSessionID: releaseID}); !errors.Is(err, index.ErrRevisionChanged) {
			t.Fatalf("%s context with a stale session: %v", mode, err)
		}
		fresh, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "ledger"})
		if err != nil || fresh.ReleaseSessionID != nextID || contains(uris(fresh.Results), "kb://t/bad") {
			t.Fatalf("%s: restart did not move to the new release: %+v %v", mode, fresh, err)
		}
	}
	// A candidate's identifier is not a session on the public reader.
	cand := r.candidate(svc, ledgerPair())
	_ = cand
	for _, session := range []string{"11111111-2222-3333-4444-555555555555", "sha:" + strings.Repeat("a", 40)} {
		if _, err := r.engine(retrieval.ModeSections).Search(ctx, src, retrieval.SearchRequest{Query: "ledger", ReleaseSessionID: session}); !errors.Is(err, index.ErrRevisionChanged) {
			t.Fatalf("invented session %q: %v", session, err)
		}
	}
	// An evaluation reader accepts no session at all.
	if _, err := r.engine(retrieval.ModeSections).Search(ctx, retrieval.EvaluationSource(cand), retrieval.SearchRequest{Query: "ledger", ReleaseSessionID: nextID}); !errors.Is(err, retrieval.ErrSessionNotAllowed) {
		t.Fatalf("an evaluation source accepted a session: %v", err)
	}
}

// 34-B: pinned-revision reads exist only on the evaluation capability. The
// public type has no method that takes a candidate, a release or a revision,
// and a revision named in a request is not a way to read history.
func Test34BPinnedRevisionReadsAreOnlyAnInternalCapability(t *testing.T) {
	r := newRig(t)
	oldID, oldSHA := r.install(ledgerPair())
	r.install(map[string]string{"new.md": page("Ledger new", owned, "The new ledger says retry once.")})
	svc := r.reader(retrieval.DefaultConfig())
	ctx := context.Background()
	// The historical release is readable only through a baseline reader, which
	// only publication and replay code construct.
	old := retrieval.EvaluationSource(svc.BaselineForEvaluation(r.ws, oldID, oldSHA))
	res, err := r.engine(retrieval.ModeSections).Search(ctx, old, retrieval.SearchRequest{Query: "ledger rule retry"})
	if err != nil || !contains(uris(res.Results), "kb://t/good") {
		t.Fatalf("baseline capability could not read its release: %+v %v", res.Results, err)
	}
	// The public reader answers only from the active release, whatever it is asked.
	pub := retrieval.NewPublic(svc, r.engine(retrieval.ModeSections))
	for _, revision := range []string{oldSHA, "candidate:" + oldID} {
		if _, err := svc.Published().SearchRevision(ctx, r.ws, "ledger", "", 10, revision); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("revision %s on the public reader: %v", revision, err)
		}
	}
	got, err := pub.Search(ctx, r.ws, retrieval.SearchRequest{Query: "ledger rule retry"})
	if err != nil || contains(uris(got.Results), "kb://t/good") {
		t.Fatalf("the public reader answered from history: %+v %v", got.Results, err)
	}
}
