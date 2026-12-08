package retrieval_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

func listURIs(ctx context.Context, t *testing.T, p *retrieval.Public, ws string) string {
	t.Helper()
	page, err := p.List(ctx, ws, retrieval.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range page.Items {
		got = append(got, it.URI)
	}
	return join(got)
}

// List hides what search and get hide: a tagged source object from callers
// without the tag, an expired data-access contract, a lifecycle past
// serve_until, and a quarantined release. A list read is logged as operation
// list, not as a search, so it does not count as a retrieval.
func TestListHidesWhatEveryReadHides(t *testing.T) {
	r := newRig(t)
	r.withSources()
	tree := ledgerPair()
	tree["wikipage.md"] = "---\ntype: Note\ntitle: Wiki ledger\nstatus: stable\nsources:\n  - resource: " + wikiDoc + "\n---\n\nThe wiki ledger says retry forever.\n"
	tree["zeta.md"] = page("Ledger zeta", owned, "The ledger zeta says retry thrice.")
	r.install(tree)
	p := retrieval.NewPublic(r.reader(retrieval.DefaultConfig()), r.engine(retrieval.ModeSections))
	bg := context.Background()
	all := "kb://t/bad,kb://t/good,kb://t/wikipage,kb://t/zeta"
	if got := listURIs(bg, t, p, r.ws); got != all {
		t.Fatalf("baseline: %s", got)
	}
	if n := r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1 AND operation='list' AND query_redacted='[list]' AND cardinality(item_uris)=4`, r.ws); n != 1 {
		t.Fatalf("list reads logged as list with their items: %d", n)
	}
	if n := r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1 AND operation='search'`, r.ws); n != 0 {
		t.Fatalf("a list read was logged as a search: %d", n)
	}

	r.exec(`INSERT INTO source_objects(workspace_id,source_id,location,state,authz_tags)
		SELECT l.workspace_id,l.source_id,l.location,'active','{group:finance}' FROM knowledge_source_links l
		WHERE l.workspace_id=$1 AND l.knowledge_uri='kb://t/wikipage'
		ON CONFLICT (workspace_id,source_id,location) DO UPDATE SET authz_tags='{group:finance}'`, r.ws)
	tagged := postgres.WithAuthzTags(bg, []string{"group:finance"})
	for name, ctx := range map[string]context.Context{"untagged": bg, "wrong tag": postgres.WithAuthzTags(bg, []string{"group:hr"})} {
		if got := listURIs(ctx, t, p, r.ws); strings.Contains(got, "wikipage") {
			t.Fatalf("%s caller listed a tagged object: %s", name, got)
		}
	}
	if got := listURIs(tagged, t, p, r.ws); got != all {
		t.Fatalf("tagged caller: %s", got)
	}

	r.exec(`UPDATE knowledge_items SET item_type='data-access',
		metadata = metadata || '{"data_access":{"classification":"workspace-shareable","scope":"workspace"},"data_access_expires_at":"2000-01-01T00:00:00Z"}'::jsonb
		WHERE workspace_id=$1 AND uri='kb://t/zeta'`, r.ws)
	if got := listURIs(tagged, t, p, r.ws); strings.Contains(got, "zeta") {
		t.Fatalf("an expired contract was listed: %s", got)
	}
	r.exec(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{lifecycle,serve_until}','"2001-01-01T00:00:00Z"')
		WHERE workspace_id=$1 AND uri='kb://t/good' AND metadata ? 'lifecycle'`, r.ws)
	if got := listURIs(tagged, t, p, r.ws); got != "kb://t/bad,kb://t/wikipage" {
		t.Fatalf("a lifecycle past serve_until was listed: %s", got)
	}

	r.exec(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation)
		SELECT id,gen_random_uuid(),published_sha,'incident','ops',1 FROM workspaces WHERE id=$1`, r.ws)
	if _, err := p.List(bg, r.ws, retrieval.ListRequest{}); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("a quarantined release was listed: %v", err)
	}
}

// A draft and a staged candidate are never listed, and stale_after applies at
// read time.
func TestListSkipsDraftsAndCandidatesAndMarksStale(t *testing.T) {
	r := newRig(t)
	tree := ledgerPair()
	tree["old.md"] = "---\ntype: Note\ntitle: Old ledger\nstatus: stable\nstale_after: 2020-01-01\n---\n\nOld ledger retry.\n"
	tree["draft.md"] = "---\ntype: Note\ntitle: Draft ledger\nstatus: draft\n---\n\nDraft ledger retry.\n"
	r.install(tree)
	p := retrieval.NewPublic(r.reader(retrieval.DefaultConfig()), r.engine(retrieval.ModeSections))
	listed, err := p.List(context.Background(), r.ws, retrieval.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sawOld := false
	for _, it := range listed.Items {
		if it.URI == "kb://t/draft" {
			t.Fatal("a draft was listed")
		}
		if it.URI == "kb://t/old" {
			sawOld = true
			if !it.Stale || !contains(it.Warnings, "stale") {
				t.Fatalf("stale_after not applied at read time: %+v", it)
			}
		}
	}
	if !sawOld {
		t.Fatal("the stale item is missing")
	}
	r.candidate(r.stager(), map[string]string{"cand.md": page("Candidate ledger", owned, "Candidate only.")})
	if got := listURIs(context.Background(), t, p, r.ws); strings.Contains(got, "cand") {
		t.Fatalf("a staged candidate was listed: %s", got)
	}
}
