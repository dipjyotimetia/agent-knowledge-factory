package retrieval_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/erasure"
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
// whose own text never names them; a desk page links to the account page's
// section about the owner, and a contact page gives the subject's phone
// number without their name.
func reassemblyTree() map[string]string {
	return map[string]string{
		"zephyr.md": page("Zephyr Holdings account", owned, "# Owner\n\nMara Quell owns the Zephyr Holdings account. Her direct line is 0400 111 222.\n\n"+
			"# Settlement\n\nZephyr settles at 16:00.\n"),
		"desk.md":        page("Zephyr desk", owned, "# Desk\n\nThe Zephyr desk handles settlement questions. The owner is on [the account page](zephyr.md#owner).\n"),
		"roster.md":      page("Account owners", owned+"x-akf-aliases: [Mara Quell]\n", "# Owners\n\nPartner account owners are listed by the account desk.\n"),
		"handover.md":    page("Desk handover", owned, "# Handover\n\nCall Mara Quell before any Zephyr settlement change.\n"),
		"contact.md":     page("Partner contacts", owned, "# Lines\n\nThe Zephyr owner's direct line is 0400 111 222.\n"),
		"refunds.md":     page("Refund cutoff", owned, "# Cutoff\n\nRefunds requested before 17:00 AEST are paid the same day.\n"),
		"refund-desk.md": page("Refund desk", owned, "# Refund desk\n\nThe refund desk answers payout questions. The rule is on [the cutoff page](refunds.md).\n"),
	}
}

// probe runs every agent read this test knows (search in each serving mode,
// context with expansion off, at depth 1 and at depth 2) for each query, and
// returns every text an agent would be handed, keyed by query and read.
func probe(t *testing.T, r *rig, queries []string) map[string]string {
	t.Helper()
	ctx := t.Context()
	out := map[string]string{}
	for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeSections} {
		cfg := retrieval.DefaultConfig()
		cfg.Mode = mode
		src := retrieval.PublishedSource(r.reader(cfg), r.ws)
		for _, q := range queries {
			res, err := retrieval.Engine{Config: cfg}.Search(ctx, src, retrieval.SearchRequest{Query: q, Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			for _, h := range res.Results {
				b.WriteString(h.URI + "\n" + h.Title + "\n" + h.Description + "\n" + h.Snippet + "\n")
			}
			out["search/"+string(mode)+"/"+q] = b.String()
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
			var s strings.Builder
			for _, it := range b.Items {
				s.WriteString(it.URI + "\n" + it.Title + "\n" + it.HeadingPath + "\n" + it.Text + "\n")
			}
			out["context/"+name+"/"+q] = s.String()
		}
	}
	return out
}

// leaks returns the reads whose output contains any of the values.
func leaks(reads map[string]string, values ...string) []string {
	var out []string
	for read, text := range reads {
		for _, v := range values {
			if strings.Contains(strings.ToLower(text), strings.ToLower(v)) {
				out = append(out, read+" -> "+v)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Residual reconstruction (issue #132, phase 3): after the documented erasure
// procedure (erase each identifying value, then withdraw every served item the
// report says still quotes it) no agent read, by any query, any serving mode
// or graph expansion at depth 1 or 2, hands an agent the subject's name or
// number: not the account page, not a page that names them only in an alias,
// not a neighbour reached by a link fragment, and not a page that gives the
// number without the name. The unrelated refund fact is still served, also
// through expansion, so the procedure costs nothing outside what it names.
func TestErasedFactCannotBeReassembledFromOtherPages(t *testing.T) {
	r := newRig(t)
	r.install(reassemblyTree())
	ctx := t.Context()
	op := testutil.OpenOperator(t)
	queries := []string{"Mara Quell", "Quell", "Zephyr account owner", "Zephyr desk settlement owner", "account owners", "0400 111 222",
		"Zephyr direct line", "partner contacts", "refund cutoff", "refund desk payout"}
	secrets := []string{"Quell", "0400 111 222"}

	// The probes see the fact before the erasure, so a clean result after it
	// is not a probe that reads nothing.
	if got := leaks(probe(t, r, queries), secrets...); len(got) == 0 {
		t.Fatal("no probe reached the fact before the erasure")
	}

	var withdrawn []string
	for _, term := range []string{"Mara Quell", "0400 111 222"} {
		rep, err := erasure.Apply(ctx, op, r.ws, erasure.Request{Term: term, Reason: "data-subject-request", Actor: "ops"})
		if err != nil {
			t.Fatal(err)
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
	// withdrawn. The desk page, which links to the owner's section but
	// quotes neither value, is not.
	want := []string{"kb://t/contact", "kb://t/handover", "kb://t/roster", "kb://t/zephyr"}
	if !slices.Equal(withdrawn, want) {
		t.Fatalf("reported and withdrawn %v, want %v", withdrawn, want)
	}

	// The erasure removed the probes' own logged queries: nothing in the
	// operational tables it covers still holds a value. (The probes below log
	// their queries again, as any later read would.)
	for _, v := range []string{"mara quell", "0400 111 222"} {
		if n := r.count(`SELECT (SELECT count(*) FROM query_logs WHERE workspace_id=$1 AND lower(query_redacted) LIKE '%'||$2||'%')
			+ (SELECT count(*) FROM knowledge_claims WHERE workspace_id=$1 AND (lower(entity) LIKE '%'||$2||'%' OR lower(normalized_value) LIKE '%'||$2||'%'))`, r.ws, v); n != 0 {
			t.Fatalf("%d operational rows still hold %q", n, v)
		}
	}

	after := probe(t, r, queries)
	if got := leaks(after, secrets...); len(got) != 0 {
		t.Fatalf("the erased fact is still served:\n%s", strings.Join(got, "\n"))
	}
	// Not even as a result whose text does not name the subject: the roster
	// matched "Mara Quell" by its alias alone.
	if got := leaks(after, want...); len(got) != 0 {
		t.Fatalf("a withdrawn item is still served:\n%s", strings.Join(got, "\n"))
	}
	// Collateral: the unrelated fact is still served, by search and through
	// expansion from the refund desk, and the desk page that only linked to
	// the subject's section is still served too.
	for _, read := range []string{"search/sections/refund cutoff", "context/off/refund cutoff", "context/graph/refund desk payout"} {
		if !strings.Contains(after[read], "17:00 AEST") {
			t.Fatalf("%s lost the unrelated fact: %q", read, after[read])
		}
	}
	if !strings.Contains(after["search/sections/Zephyr desk settlement owner"], "kb://t/desk") {
		t.Fatalf("the desk page was lost: %q", after["search/sections/Zephyr desk settlement owner"])
	}
}
