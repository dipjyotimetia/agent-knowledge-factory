package retrieval_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
)

// A term erasure deletes the vectors of the sections that quote the term, but
// the quoting item is still served until a Git change is published. The next
// re-embed pass must not send those sections to the provider again.
func TestTermErasureIsNotUndoneByTheNextReembed(t *testing.T) {
	r := newRig(t)
	r.install(vectorTree())
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := t.Context()
	first := newFake()
	if stored, _, err := vectorEngine(first, "policy-v1", false).EmbedPending(ctx, src, 100); err != nil || stored == 0 {
		t.Fatalf("embed: stored=%d %v", stored, err)
	}
	if !strings.Contains(first.sent(), "Retry-After") {
		t.Fatal("the section that quotes the term was never embedded")
	}

	rep, err := erasure.Apply(ctx, testutil.OpenOperator(t), r.ws, erasure.Request{Term: "Retry-After", Reason: "data-subject-request", Actor: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Counts["embeddings"] == 0 || len(rep.Quoting) == 0 || rep.Notice != erasure.ServedNotice {
		t.Fatalf("report: counts=%v quoting=%v notice=%q", rep.Counts, rep.Quoting, rep.Notice)
	}

	again := newFake()
	stored, _, err := vectorEngine(again, "policy-v1", false).EmbedPending(ctx, src, 100)
	if err != nil {
		t.Fatal(err)
	}
	if stored != 0 || strings.Contains(again.sent(), "Retry-After") {
		t.Fatalf("re-embed after erasure stored %d and sent %q", stored, again.sent())
	}
	// A new embedding space re-embeds every other served section, so only the
	// erased digests are denied.
	fresh := newFake()
	fresh.spec.Version = "v2"
	stored, _, err = vectorEngine(fresh, "policy-v1", false).EmbedPending(ctx, src, 100)
	if err != nil || stored == 0 || strings.Contains(fresh.sent(), "Retry-After") {
		t.Fatalf("new space: stored=%d sent=%q %v", stored, fresh.sent(), err)
	}
}

// reassemblyTree holds one fact about a data subject, the pages around it and
// an unrelated fact that must survive the erasure. The subject's name is on
// the account page, in a handover note, and as an alias of a roster page
// whose own text never names them; an escalation desk page links to the
// account page's section about the owner without naming anyone, and a
// contact page gives the subject's number without their name. A payout desk
// links to the unrelated refund rule the same way.
func reassemblyTree() map[string]string {
	return map[string]string{
		"zephyr.md": page("Zephyr Holdings account", owned, "# Owner\n\nMara Quell owns the Zephyr Holdings account. Her direct line is 0400 111 222.\n\n"+
			"# Settlement\n\nZephyr settles at 16:00.\n"),
		"desk.md":        page("Escalation desk", owned, "# Desk\n\nThe escalation desk answers urgent calls. Who to ring is on [the account page](zephyr.md#owner).\n"),
		"roster.md":      page("Account owners", owned+"x-akf-aliases: [Mara Quell]\n", "# Owners\n\nPartner account owners are kept by the account team.\n"),
		"handover.md":    page("Settlement handover", owned, "# Handover\n\nBefore any Zephyr settlement change, ring Mara Quell.\n"),
		"contact.md":     page("Partner contacts", owned, "# Lines\n\nThe Zephyr owner's direct line is 0400 111 222.\n"),
		"refunds.md":     page("Refund cutoff", owned, "# Cutoff\n\nRefunds requested before 17:00 AEST are paid the same day.\n"),
		"payout-desk.md": page("Payout desk", owned, "# Payout desk\n\nThe payout desk answers payout questions. The rule is on [the cutoff page](refunds.md).\n"),
	}
}

var reassemblyURIs = []string{"kb://t/zephyr", "kb://t/desk", "kb://t/roster", "kb://t/handover", "kb://t/contact", "kb://t/refunds", "kb://t/payout-desk"}

// reads is what every probed read handed out: the whole response as JSON,
// and the items it returned as "uri" (search, list, get) or "uri|reason"
// (context).
type reads struct {
	text  map[string]string
	items map[string][]string
}

// probe runs the agent reads this test covers for each query: search in the
// lexical and section modes, context assembly with expansion off, at depth 1
// and at depth 2, get of every URI of the tree and one list page.
func probe(t *testing.T, r *rig, queries []string) reads {
	t.Helper()
	ctx := t.Context()
	out := reads{text: map[string]string{}, items: map[string][]string{}}
	record := func(key string, v any, items []string) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out.text[key], out.items[key] = string(raw), items
	}
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		cfg := retrieval.DefaultConfig()
		cfg.Mode = mode
		src := retrieval.PublishedSource(r.reader(cfg), r.ws)
		for _, q := range queries {
			res, err := retrieval.Engine{Config: cfg}.Search(ctx, src, retrieval.SearchRequest{Query: q, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			var items []string
			for _, h := range res.Results {
				items = append(items, h.URI)
			}
			record("search/"+string(mode)+"/"+q, res, items)
		}
	}
	for name, g := range map[string]retrieval.GraphConfig{"off": {}, "graph": {Weight: 1}, "graph-depth2": {Weight: 1, Depth: 2}} {
		cfg := retrieval.DefaultConfig()
		cfg.Mode = retrieval.ModeSections
		cfg.Graph = g
		src := retrieval.PublishedSource(r.reader(cfg), r.ws)
		for _, q := range queries {
			b, err := retrieval.Engine{Config: cfg}.Context(ctx, src, retrieval.ContextRequest{Query: q})
			if err != nil {
				t.Fatal(err)
			}
			var items []string
			for _, it := range b.Items {
				items = append(items, it.URI+"|"+it.Reason)
			}
			record("context/"+name+"/"+q, b, items)
		}
	}
	reader := r.reader(retrieval.DefaultConfig()).Published()
	for _, uri := range reassemblyURIs {
		item, err := reader.Get(ctx, r.ws, uri, "")
		switch {
		case errors.Is(err, index.ErrNotFound):
			record("get/"+uri, nil, nil)
		case err != nil:
			t.Fatal(err)
		default:
			record("get/"+uri, item, []string{uri})
		}
	}
	list, err := reader.List(ctx, r.ws, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, h := range list.Items {
		listed = append(listed, h.URI)
	}
	record("list", list.Items, listed)
	return out
}

// leaks returns the reads whose output contains any of the values.
func leaks(text map[string]string, values ...string) []string {
	var out []string
	for read, s := range text {
		for _, v := range values {
			if strings.Contains(strings.ToLower(s), strings.ToLower(v)) {
				out = append(out, read+" -> "+v)
			}
		}
	}
	slices.Sort(out)
	return out
}

func hasItem(items []string, uri string) bool {
	return slices.ContainsFunc(items, func(it string) bool { return it == uri || strings.HasPrefix(it, uri+"|") })
}

// Residual reconstruction (issue #132, phase 3): after the documented erasure
// procedure (erase each identifying value, then withdraw every served item a
// report lists) none of the reads probe makes, by any of its queries, hands
// out the subject's name or number, or any withdrawn item: not the account
// page, not the roster that names them only in an alias, not the account
// page's owner section that graph expansion reached from the escalation
// desk, and not the contact page that gives the number without the name.
// Everything else that was served before is still served, and the unrelated
// refund rule still arrives through expansion; the only loss is the rest of
// the withdrawn pages, measured here as the Zephyr settlement time.
func TestErasedFactCannotBeReassembledFromOtherPages(t *testing.T) {
	r := newRig(t)
	r.install(reassemblyTree())
	ctx := t.Context()
	op := testutil.OpenOperator(t)
	queries := []string{"Mara Quell", "Quell", "Zephyr account owner", "escalation desk urgent calls", "account owners", "0400 111 222",
		"Zephyr direct line", "partner contacts", "refund cutoff", "payout desk questions"}
	secrets := []string{"Quell", "0400 111 222"}
	const expansion, payout = "escalation desk urgent calls", "payout desk questions"

	// Each way to the fact is reached before the erasure, so a clean result
	// after it is not a probe that reads nothing.
	before := probe(t, r, queries)
	switch {
	case !hasItem(before.items["search/sections/Mara Quell"], "kb://t/roster"):
		t.Fatalf("the alias did not reach the roster: %v", before.items["search/sections/Mara Quell"])
	case !slices.Contains(before.items["context/graph/"+expansion], "kb://t/zephyr|related"),
		hasItem(before.items["context/off/"+expansion], "kb://t/zephyr"):
		t.Fatalf("expansion did not bring the owner section: on %v off %v", before.items["context/graph/"+expansion], before.items["context/off/"+expansion])
	case !strings.Contains(before.text["context/graph/"+expansion], "Mara Quell"):
		t.Fatal("the related section did not carry the name")
	case !hasItem(before.items["search/sections/Zephyr direct line"], "kb://t/contact"):
		t.Fatalf("the number alone was not reached: %v", before.items["search/sections/Zephyr direct line"])
	case len(leaks(before.text, "16:00")) == 0:
		t.Fatal("the settlement time was not served before")
	}

	var withdrawn []string
	for i, term := range []string{"Mara Quell", "0400 111 222"} {
		rep, err := erasure.Apply(ctx, op, r.ws, erasure.Request{Term: term, Reason: "data-subject-request", Actor: "ops"})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && rep.Counts["query_logs"] == 0 {
			t.Fatal("the probes' logged queries for the name were not erased")
		}
		for _, q := range rep.Quoting {
			if q.Active && !slices.Contains(withdrawn, q.URI) {
				r.withdraw(q.URI)
				withdrawn = append(withdrawn, q.URI)
			}
		}
	}
	slices.Sort(withdrawn)
	// The roster names the subject only in its aliases, and the contact page
	// gives the number without the name: both are reported, so both are
	// withdrawn. The escalation desk, which links to the owner's section
	// but quotes neither value, is not.
	want := []string{"kb://t/contact", "kb://t/handover", "kb://t/roster", "kb://t/zephyr"}
	if !slices.Equal(withdrawn, want) {
		t.Fatalf("reported and withdrawn %v, want %v", withdrawn, want)
	}
	// No logged query holds a whole value any more. A query for a part of
	// one ("Quell") is a different term and stays until it is erased too;
	// the probes below log their queries again, as any later read would.
	for _, v := range []string{"mara quell", "0400 111 222"} {
		if n := r.count(`SELECT count(*) FROM query_logs WHERE workspace_id=$1 AND strpos(lower(query_redacted), $2) > 0`, r.ws, v); n != 0 {
			t.Fatalf("%d logged queries still hold %q", n, v)
		}
	}

	after := probe(t, r, queries)
	if got := leaks(after.text, secrets...); len(got) != 0 {
		t.Fatalf("the erased fact is still served:\n%s", strings.Join(got, "\n"))
	}
	for read, items := range after.items {
		for _, uri := range want {
			if hasItem(items, uri) {
				t.Fatalf("%s still returns the withdrawn %s", read, uri)
			}
		}
	}
	// Collateral: every item a read returned before that was not withdrawn
	// is still returned by it, the refund rule still arrives through
	// expansion from the payout desk, and the cost is the rest of the
	// withdrawn pages.
	for read, items := range before.items {
		for _, it := range items {
			uri, _, _ := strings.Cut(it, "|")
			if !slices.Contains(want, uri) && !hasItem(after.items[read], uri) {
				t.Fatalf("%s lost %s: before %v, after %v", read, uri, items, after.items[read])
			}
		}
	}
	for _, rd := range []reads{before, after} {
		if !slices.Contains(rd.items["context/graph/"+payout], "kb://t/refunds|related") || hasItem(rd.items["context/off/"+payout], "kb://t/refunds") {
			t.Fatalf("the refund rule did not arrive through expansion alone: %v", rd.items["context/graph/"+payout])
		}
	}
	if got := leaks(after.text, "16:00"); len(got) != 0 {
		t.Fatalf("the withdrawn account page's settlement time is still served: %v", got)
	}
}
