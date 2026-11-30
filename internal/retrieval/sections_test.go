package retrieval_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

func ledgerTree() map[string]string {
	return map[string]string{
		"fields.md":             page("Movement event fields", "x-akf-domain: events\nx-akf-owner: team-a\n", "# Schema\n\nThe `money.amount` field is decimal text, never a JSON number.\n\n# Notes\n\nThe `occurredAt` field is an ISO-8601 instant.\n"),
		"outbox.md":             page("Outbox retention", "x-akf-domain: events\nx-akf-owner: team-a\n", "# Retention\n\nPublished outbox rows are deleted after 14 days.\n\n# Format\n\nSet `KAFKA_VALUE_FORMAT` to choose the wire format.\n"),
		"limits.md":             page("Payment limits", "x-akf-domain: payments\nx-akf-owner: team-a\n", "# Limits\n\nThe retail daily limit is 10,000 AUD.\n\n# Caveats\n\nA payment above the limit is rejected, never queued.\n"),
		"skills/retry/SKILL.md": "---\nname: retry\ndescription: Retry a payment safely.\nlicense: Apache-2.0\n---\n\n# Procedure\n\nKeep the same idempotency key when you retry.\n",
	}
}

// 34-A: relevant sections are ranked deterministically for an identifier and a
// paraphrase, and the same query always returns the same sections in the same order.
func Test34ARelevantSectionsRankDeterministically(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	svc := r.reader(retrieval.DefaultConfig())
	e := r.engine(retrieval.ModeSections)
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := context.Background()
	for _, tc := range []struct{ query, uri, heading string }{
		{"money.amount", "kb://t/fields", "Schema"},
		{"KAFKA_VALUE_FORMAT", "kb://t/outbox", "Format"},
		{"how long are published outbox rows kept", "kb://t/outbox", "Retention"},
		{"retail daily limit", "kb://t/limits", "Limits"},
	} {
		first, err := e.Search(ctx, src, retrieval.SearchRequest{Query: tc.query})
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Results) == 0 || first.Results[0].URI != tc.uri || first.Results[0].HeadingPath != tc.heading {
			t.Fatalf("%q: results %+v", tc.query, first.Results)
		}
		for i := 0; i < 5; i++ {
			again, err := e.Search(ctx, src, retrieval.SearchRequest{Query: tc.query})
			if err != nil {
				t.Fatal(err)
			}
			if join(uris(again.Results)) != join(uris(first.Results)) || join(sectionIDs(again.Results)) != join(sectionIDs(first.Results)) {
				t.Fatalf("%q: ranking changed between runs: %v vs %v", tc.query, again.Results, first.Results)
			}
		}
		for i, h := range first.Results {
			if h.Rank != i+1 || h.SectionID == "" {
				t.Fatalf("%q: rank %d section %q at %d", tc.query, h.Rank, h.SectionID, i)
			}
		}
	}
}

// 34-A: exact identifier matches beat a looser prose match, a title or heading
// match beats a body mention, and ties break by URI then ordinal.
func Test34AIdentifierHeadingAndTieBreakOrder(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"a-prose.md":   page("Notes", owned, "# Misc\n\nSome teams discuss payment retry in passing here."),
		"b-heading.md": page("Payments", owned, "# Payment retry\n\nSee the policy."),
		"c-exact.md":   page("Gateway", owned, "# Calls\n\nCall `PaymentService.RetryPayment` to retry."),
		"d-twin.md":    page("Twin", owned, "# Twin\n\nidentical gamma words appear here."),
		"e-twin.md":    page("Twin", owned, "# Twin\n\nidentical gamma words appear here."),
	})
	e := r.engine(retrieval.ModeSections)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := context.Background()
	res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "PaymentService.RetryPayment"})
	if err != nil || len(res.Results) == 0 || res.Results[0].URI != "kb://t/c-exact" {
		t.Fatalf("exact symbol first: %+v %v", res.Results, err)
	}
	res, err = e.Search(ctx, src, retrieval.SearchRequest{Query: "payment retry"})
	if err != nil || len(res.Results) < 2 || res.Results[0].URI != "kb://t/b-heading" {
		t.Fatalf("heading beats body mention: %+v %v", res.Results, err)
	}
	res, err = e.Search(ctx, src, retrieval.SearchRequest{Query: "identical gamma words"})
	if err != nil || len(res.Results) != 2 || res.Results[0].URI != "kb://t/d-twin" || res.Results[1].URI != "kb://t/e-twin" {
		t.Fatalf("ties break by URI: %+v %v", res.Results, err)
	}
}

// 34-A: domain and type filters are exact and are applied in SQL before
// ranking. An invalid filter is an error and never a wider search.
func Test34ADomainAndTypeFiltersAreExact(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	e := r.engine(retrieval.ModeSections)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := context.Background()
	res, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "limit rows days", Domain: "events"})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range res.Results {
		if h.URI == "kb://t/limits" {
			t.Fatalf("a payments item answered an events query: %+v", res.Results)
		}
	}
	if len(res.Results) == 0 {
		t.Fatal("the events item was not returned")
	}
	res, err = e.Search(ctx, src, retrieval.SearchRequest{Query: "retry", Type: "skill"})
	if err != nil || len(res.Results) != 1 || res.Results[0].ItemType != "skill" {
		t.Fatalf("type filter: %+v %v", res.Results, err)
	}
	res, err = e.Search(ctx, src, retrieval.SearchRequest{Query: "retry", Type: "concept"})
	if err != nil || len(res.Results) != 0 {
		t.Fatalf("type=concept returned a skill: %+v %v", res.Results, err)
	}
	for _, bad := range []retrieval.SearchRequest{
		{Query: "x1", Type: "script"}, {Query: "x1", Domain: "Not A Domain"}, {Query: "x1", TaskKind: "execute"},
		{Query: "x1", ReleaseSessionID: "a; DROP TABLE"}, {Query: ""}, {Query: strings.Repeat("a", 201)},
	} {
		if _, err := e.Search(ctx, src, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if _, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "x1", Type: "script"}); !errors.Is(err, retrieval.ErrInvalid) {
		t.Fatalf("an unknown type is %v", err)
	}
}

// 34-A: a section's span is exact. The cited bytes of the item are the text
// that was returned, and the identifier is stable across reads of the revision.
func Test34ACitationSpansAreExact(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	svc := r.reader(retrieval.DefaultConfig())
	e := r.engine(retrieval.ModeSections)
	src := retrieval.PublishedSource(svc, r.ws)
	ctx := context.Background()
	bundle, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "money.amount occurredAt"})
	if err != nil || len(bundle.Items) == 0 {
		t.Fatalf("bundle %+v %v", bundle, err)
	}
	for i, it := range bundle.Items {
		cite := bundle.Citations[i]
		item, err := svc.Get(ctx, r.ws, it.URI, "")
		if err != nil {
			t.Fatal(err)
		}
		if item.Body[cite.ByteStart:cite.ByteEnd] != it.Text {
			t.Fatalf("citation %s does not span the returned text", cite.ID)
		}
		if cite.URI != it.URI || cite.ReleaseSHA != it.Revision || cite.SectionID != it.SectionID || it.Citation != cite.ID {
			t.Fatalf("citation %+v does not match item %+v", cite, it)
		}
	}
	again, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "money.amount occurredAt"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range bundle.Items {
		if again.Items[i].SectionID != bundle.Items[i].SectionID {
			t.Fatalf("a section id changed within one revision")
		}
	}
}

// 34-A: the same algorithm and configuration rank the active release, a pinned
// baseline and a private candidate. They differ only in what they may see.
func Test34ACandidateBaselineAndActiveRankIdentically(t *testing.T) {
	r := newRig(t)
	releaseID, sha := r.install(ledgerTree())
	svc := r.reader(retrieval.DefaultConfig())
	cand := r.candidate(svc, ledgerTree())
	e := r.engine(retrieval.ModeSections)
	ctx := context.Background()
	sources := map[string]retrieval.Source{
		"active":    retrieval.PublishedSource(svc, r.ws),
		"baseline":  retrieval.EvaluationSource(svc.BaselineForEvaluation(r.ws, releaseID, sha)),
		"candidate": retrieval.EvaluationSource(cand),
	}
	for _, query := range []string{"money.amount", "daily limit", "retry a payment", "outbox rows deleted after days", "nothing like this exists anywhere"} {
		var want string
		var wantSections string
		for _, name := range []string{"active", "baseline", "candidate"} {
			res, err := e.Search(ctx, sources[name], retrieval.SearchRequest{Query: query})
			if err != nil {
				t.Fatalf("%s %q: %v", name, query, err)
			}
			got, gotSections := join(uris(res.Results)), join(sectionIDs(res.Results))
			if name == "active" {
				want, wantSections = got, gotSections
				continue
			}
			if got != want || gotSections != wantSections {
				t.Fatalf("%q: %s ranks %s / %s, active ranks %s / %s", query, name, got, gotSections, want, wantSections)
			}
		}
	}
	// A candidate reads its own tree, not the active one.
	changed := ledgerTree()
	delete(changed, "limits.md")
	other := r.candidate(svc, changed)
	res, err := e.Search(ctx, retrieval.EvaluationSource(other), retrieval.SearchRequest{Query: "retail daily limit"})
	if err != nil || len(res.Results) != 0 {
		t.Fatalf("the candidate without the page still returned it: %+v %v", res.Results, err)
	}
	var _ index.Hit
}
