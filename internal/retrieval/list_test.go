package retrieval_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func listAll(t *testing.T, p *retrieval.Public, ws string, req retrieval.ListRequest) []string {
	t.Helper()
	var got []string
	for range 20 {
		page, err := p.List(context.Background(), ws, req)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Items {
			if it.Snippet != "" {
				t.Fatalf("a list item carries body text: %+v", it)
			}
			got = append(got, it.URI)
		}
		if page.NextCursor == "" {
			return got
		}
		req.Cursor = page.NextCursor
	}
	t.Fatal("the list did not end")
	return nil
}

// 34-B for knowledge.list: a list reads through the same visibility statement
// as search and context. A withdrawn item and an item resting on a revoked
// source are absent, a neighbour is listed, and pages follow URI order.
func Test34BListUsesTheSameVisibilityAsEveryRead(t *testing.T) {
	r := newRig(t)
	r.withSources()
	tree := ledgerPair()
	tree["wikipage.md"] = "---\ntype: Note\ntitle: Wiki ledger\nstatus: stable\nsources:\n  - resource: " + wikiDoc + "\n---\n\nThe wiki ledger says retry forever.\n"
	r.install(tree)
	p := retrieval.NewPublic(r.reader(retrieval.DefaultConfig()), r.engine(retrieval.ModeSections))
	if got := join(listAll(t, p, r.ws, retrieval.ListRequest{Limit: 1})); got != "kb://t/bad,kb://t/good,kb://t/wikipage" {
		t.Fatalf("paged list: %s", got)
	}
	r.withdraw("kb://t/bad")
	r.revokeSource("wiki")
	if got := join(listAll(t, p, r.ws, retrieval.ListRequest{})); got != "kb://t/good" {
		t.Fatalf("list after withdrawal and revocation: %s", got)
	}
	if got := listAll(t, p, r.ws, retrieval.ListRequest{Type: "skill"}); len(got) != 0 {
		t.Fatalf("type filter: %v", got)
	}
	for _, bad := range []retrieval.ListRequest{{Limit: 65}, {Limit: -1}, {Type: "secret"},
		{Cursor: "\x00"}, {Cursor: "kb://t/\xff"}, {Cursor: "not-a-uri"}, {Cursor: "kb://t/a b"}} {
		if _, err := p.List(context.Background(), r.ws, bad); !errors.Is(err, retrieval.ErrInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	r.exec(`UPDATE workspaces SET retrieval_unavailable=true WHERE id=$1`, r.ws)
	if _, err := p.List(context.Background(), r.ws, retrieval.ListRequest{}); !errors.Is(err, index.ErrUnavailable) {
		t.Fatalf("a disabled release was listed: %v", err)
	}
}

// One workspace never lists another's items.
func TestListIsWorkspaceScoped(t *testing.T) {
	a, b := newRig(t), newRig(t)
	a.install(map[string]string{"a.md": page("Ledger alpha", owned, "ALPHA ledger.")})
	b.install(map[string]string{"b.md": page("Ledger beta", owned, "BETA ledger.")})
	p := retrieval.NewPublic(a.reader(retrieval.DefaultConfig()), a.engine(retrieval.ModeSections))
	if got := join(listAll(t, p, a.ws, retrieval.ListRequest{})); got != "kb://t/a" {
		t.Fatalf("workspace A list: %s", got)
	}
}
