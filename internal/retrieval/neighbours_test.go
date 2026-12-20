package retrieval_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
)

// hubTree is a hub page that links to one neighbour per reason an item may
// stop being served, plus a page that shares the hub's entity. The link to the
// withdrawn page names one of its sections, so a link fragment is hidden too.
func hubTree() map[string]string {
	return map[string]string{
		"hub.md": page("Ledger hub", owned, "# Rule\n\nThe ledger hub says deduplicate by `entryId`.\n\n"+
			"See [plain](plain.md), [withdrawn](withdrawn.md#detail), [wiki](wiki.md), [window](window.md), "+
			"[contract](contract.md), [scoped](scoped.md) and [draft](draft.md).\n"),
		"plain.md":     page("Plain neighbour", owned, "Plain neighbour text."),
		"withdrawn.md": page("Withdrawn neighbour", owned, "# Detail\n\nWithdrawn neighbour text."),
		"wiki.md": "---\ntype: Note\ntitle: Wiki neighbour\nstatus: stable\n" + owned + "sources:\n  - resource: " + wikiDoc +
			"\n---\n\nWiki neighbour text.\n",
		"window.md":   page("Window neighbour", owned, "Window neighbour text."),
		"contract.md": page("Contract neighbour", owned, "Contract neighbour text."),
		"scoped.md":   page("Scoped neighbour", owned, "Scoped neighbour text."),
		"draft.md":    "---\ntype: Note\ntitle: Draft neighbour\nstatus: draft\n---\n\nDraft neighbour text.\n",
		"sibling.md":  page("Sibling", owned, "The sibling also says deduplicate by `entryId`."),
	}
}

func neighbourQ(seeds ...string) index.SectionQuery {
	return index.SectionQuery{Text: "ledger", Tsquery: "ledger", Terms: []string{"ledger"}, Mode: "neighbours", URIs: seeds, Kinds: graph.Kinds}
}

func neighbourURIs(ctx context.Context, t *testing.T, svc *index.Service, ws string) []string {
	t.Helper()
	pool, err := svc.Published().SectionPool(ctx, ws, "", neighbourQ("kb://t/hub"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range pool.Hits {
		if !slices.Contains(out, h.URI) {
			out = append(out, h.URI)
		}
	}
	slices.Sort(out)
	return out
}

// Every reason an item is not served also hides it as a neighbour: a draft,
// an operator withdrawal, a source that is tagged for other callers or
// revoked, a lifecycle window that closed, an expired data-access contract, a
// scope narrower than the workspace, a quarantined release and an edge whose
// target exists only in another workspace. The edge itself is still there:
// visibility is decided at read time, by the same statement as every read.
func TestNeighboursHideWhatEveryReadHides(t *testing.T) {
	r := newRig(t)
	r.pol = lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{{ID: "dedupe", Predicate: "dedupe-key", Subject: "ledger-entries",
		Pattern: "deduplicate by `([A-Za-z]+)`"}}}
	if err := r.pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	r.withSources()
	r.install(hubTree())
	svc := r.reader(retrieval.DefaultConfig())
	bg := t.Context()
	want := []string{"kb://t/contract", "kb://t/plain", "kb://t/scoped", "kb://t/sibling", "kb://t/wiki", "kb://t/window", "kb://t/withdrawn"}
	check := func(ctx context.Context, step string, gone ...string) {
		t.Helper()
		want = slices.DeleteFunc(want, func(u string) bool { return slices.Contains(gone, u) })
		if got := neighbourURIs(ctx, t, svc, r.ws); !slices.Equal(got, want) {
			t.Fatalf("%s: neighbours %v, want %v", step, got, want)
		}
	}
	// The draft is never a neighbour: it is not approved.
	check(bg, "baseline")
	edges := r.count(`SELECT count(*) FROM knowledge_edges WHERE workspace_id=$1`, r.ws)

	r.withdraw("kb://t/withdrawn")
	check(bg, "withdrawal", "kb://t/withdrawn")

	r.exec(`INSERT INTO source_objects(workspace_id,source_id,location,state,authz_tags)
		SELECT l.workspace_id,l.source_id,l.location,'active','{group:finance}' FROM knowledge_source_links l
		WHERE l.workspace_id=$1 AND l.knowledge_uri='kb://t/wiki'
		ON CONFLICT (workspace_id,source_id,location) DO UPDATE SET authz_tags='{group:finance}'`, r.ws)
	if got := neighbourURIs(postgres.WithAuthzTags(bg, []string{"group:finance"}), t, svc, r.ws); !slices.Contains(got, "kb://t/wiki") {
		t.Fatalf("a caller with the tag lost the tagged neighbour: %v", got)
	}
	check(postgres.WithAuthzTags(bg, []string{"group:hr"}), "tags", "kb://t/wiki")
	r.revokeSource("wiki")
	if got := neighbourURIs(postgres.WithAuthzTags(bg, []string{"group:finance"}), t, svc, r.ws); slices.Contains(got, "kb://t/wiki") {
		t.Fatalf("a revoked source's item was a neighbour: %v", got)
	}

	r.exec(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{lifecycle,serve_until}','"2001-01-01T00:00:00Z"')
		WHERE workspace_id=$1 AND uri='kb://t/window'`, r.ws)
	check(bg, "lifecycle window", "kb://t/window")

	r.exec(`UPDATE knowledge_items SET item_type='data-access',
		metadata = metadata || '{"data_access":{"classification":"workspace-shareable","scope":"workspace"},"data_access_expires_at":"2000-01-01T00:00:00Z"}'::jsonb
		WHERE workspace_id=$1 AND uri='kb://t/contract'`, r.ws)
	check(bg, "data-access expiry", "kb://t/contract")

	r.exec(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{lifecycle,scope}','"team:ledger"')
		WHERE workspace_id=$1 AND uri='kb://t/scoped'`, r.ws)
	check(bg, "scope", "kb://t/scoped")

	// An edge whose target URI is served only in another workspace finds
	// nothing here, even with a row written straight into this workspace.
	other := newRig(t)
	other.install(map[string]string{"elsewhere.md": page("Elsewhere ledger", owned, "Elsewhere ledger text.")})
	r.exec(`INSERT INTO knowledge_edges(workspace_id,knowledge_item_id,ordinal,kind,target_uri)
		SELECT ki.workspace_id, ki.id, 63, 'links-to', 'kb://t/elsewhere' FROM knowledge_items ki
		JOIN workspaces w ON w.id=ki.workspace_id AND w.published_sha=ki.git_sha
		WHERE ki.workspace_id=$1 AND ki.uri='kb://t/hub'`, r.ws)
	check(bg, "another workspace")
	if n := r.count(`SELECT count(*) FROM knowledge_edges WHERE workspace_id=$1`, r.ws); n != edges+1 {
		t.Fatalf("edges changed with visibility: %d, want %d", n, edges+1)
	}

	r.exec(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation)
		SELECT id,gen_random_uuid(),published_sha,'incident','ops',1 FROM workspaces WHERE id=$1`, r.ws)
	if _, err := svc.Published().SectionPool(bg, r.ws, "", neighbourQ("kb://t/hub")); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("a quarantined release answered a neighbour read: %v", err)
	}
}

// A neighbour read of a private candidate sees the candidate's own edges and
// items, never the active release's, and the published reader never sees the
// candidate's.
func TestNeighboursOfACandidateStayInTheCandidate(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md":   page("Ledger hub", owned, "See [old](old.md)."),
		"old.md":   page("Old neighbour", owned, "Old neighbour text."),
		"other.md": page("Other", owned, "Other text."),
	})
	cand := r.candidate(r.stager(), map[string]string{
		"hub.md": page("Ledger hub", owned, "See [new](new.md)."),
		"new.md": page("New neighbour", owned, "New neighbour text."),
	})
	pool, err := retrieval.EvaluationSource(cand).Sections(t.Context(), neighbourQ("kb://t/hub"), "")
	if err != nil || len(pool.Hits) != 1 || pool.Hits[0].URI != "kb://t/new" {
		t.Fatalf("candidate neighbours %+v %v", pool.Hits, err)
	}
	svc := r.reader(retrieval.DefaultConfig())
	if got := neighbourURIs(t.Context(), t, svc, r.ws); !slices.Equal(got, []string{"kb://t/old"}) {
		t.Fatalf("published neighbours %v", got)
	}
	// A seed that is not an item of the release resolves nothing.
	pool, err = svc.Published().SectionPool(t.Context(), r.ws, "", neighbourQ("kb://t/"+uuid.NewString()))
	if err != nil || len(pool.Hits) != 0 {
		t.Fatalf("unknown seed: %+v %v", pool.Hits, err)
	}
}

// A second hop never passes through an item that may not be served: once
// the middle item is withdrawn, the item beyond it is no longer reached.
func TestDepthTwoDoesNotPassThroughAnUnservedItem(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md":    page("Ledger hub", owned, "See [middle](middle.md)."),
		"middle.md": page("Middle", owned, "See [beyond](beyond.md)."),
		"beyond.md": page("Beyond", owned, "Beyond text."),
	})
	svc := r.reader(retrieval.DefaultConfig())
	read := func() []string {
		q := neighbourQ("kb://t/hub")
		q.Depth = 2
		pool, err := svc.Published().SectionPool(t.Context(), r.ws, "", q)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range pool.Hits {
			out = append(out, h.URI)
			if h.URI == "kb://t/beyond" && (len(h.Via) != 1 || !slices.Equal(h.Via[0].Kinds, []string{"links-to", "links-to"})) {
				t.Fatalf("via %+v", h.Via)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := read(); !slices.Equal(got, []string{"kb://t/beyond", "kb://t/middle"}) {
		t.Fatalf("depth 2: %v", got)
	}
	r.withdraw("kb://t/middle")
	if got := read(); len(got) != 0 {
		t.Fatalf("depth 2 through a withdrawn item: %v", got)
	}
}
