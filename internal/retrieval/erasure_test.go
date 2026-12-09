package retrieval_test

import (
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
