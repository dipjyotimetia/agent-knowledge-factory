package retrieval_test

import (
	"context"
	"reflect"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// 34-B: a public surface cannot hold the candidate-reader capability. Public has
// three read methods of the active release (search, context, list), each takes
// a request that names no workspace, release or candidate, and neither type nor
// method can return an evaluation reader.
func Test34BPublicTypeHasNoCandidateCapability(t *testing.T) {
	typ := reflect.TypeOf(&retrieval.Public{})
	var methods []string
	for i := 0; i < typ.NumMethod(); i++ {
		m := typ.Method(i)
		methods = append(methods, m.Name)
		for j := 0; j < m.Type.NumIn(); j++ {
			in := m.Type.In(j)
			if in == reflect.TypeOf(index.EvaluationReader{}) || in == reflect.TypeOf((*retrieval.Source)(nil)).Elem() {
				t.Fatalf("Public.%s accepts a reader capability: %v", m.Name, in)
			}
		}
		for j := 0; j < m.Type.NumOut(); j++ {
			if m.Type.Out(j) == reflect.TypeOf(index.EvaluationReader{}) {
				t.Fatalf("Public.%s returns a candidate reader", m.Name)
			}
		}
	}
	if join(sorted(methods)) != "Context,List,Mode,Search" {
		t.Fatalf("Public methods: %v", methods)
	}
	// The request types carry no field that names what to read.
	for _, typ := range []reflect.Type{reflect.TypeOf(retrieval.SearchRequest{}), reflect.TypeOf(retrieval.ContextRequest{}), reflect.TypeOf(retrieval.ListRequest{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := typ.Field(i).Name
			for _, banned := range []string{"Workspace", "Candidate", "Revision", "Baseline", "SHA", "Release"} {
				if name == "ReleaseSessionID" {
					continue
				}
				if len(name) >= len(banned) && name[:len(banned)] == banned {
					t.Fatalf("%s has a field %s", typ.Name(), name)
				}
			}
		}
	}
}

// 34-A: an item indexed before sections existed is one labelled legacy section.
// It is served under the same gates and says so, and the next index replaces it.
func Test34ALegacyItemWithoutSectionsIsServedAndLabelled(t *testing.T) {
	r := newRig(t)
	r.install(ledgerTree())
	svc := r.reader(retrieval.DefaultConfig())
	src := retrieval.PublishedSource(svc, r.ws)
	e := r.engine(retrieval.ModeSections)
	ctx := context.Background()
	indexed, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit"})
	if err != nil || len(indexed.Results) == 0 || contains(indexed.Results[0].Warnings, "sections-not-indexed") {
		t.Fatalf("an indexed item: %+v %v", indexed.Results, err)
	}
	if n := r.count(`SELECT count(*) FROM knowledge_sections s JOIN knowledge_items ki ON (ki.workspace_id, ki.id) = (s.workspace_id, s.knowledge_item_id)
		WHERE ki.workspace_id = $1 AND ki.uri = 'kb://t/limits'`, r.ws); n == 0 {
		t.Fatalf("section rows %d", n)
	}
	r.exec(`DELETE FROM knowledge_sections WHERE workspace_id=$1`, r.ws)
	legacy, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit"})
	if err != nil || len(legacy.Results) == 0 || legacy.Results[0].URI != "kb://t/limits" || !contains(legacy.Results[0].Warnings, "sections-not-indexed") {
		t.Fatalf("a legacy item: %+v %v", legacy.Results, err)
	}
	bundle, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "retail daily limit"})
	if err != nil || len(bundle.Items) == 0 || !contains(bundle.Warnings, "sections-not-indexed:kb://t/limits") {
		t.Fatalf("legacy context: %+v %v", bundle, err)
	}
	// The same gates apply to it.
	r.withdraw("kb://t/limits")
	after, err := e.Search(ctx, src, retrieval.SearchRequest{Query: "retail daily limit"})
	if err != nil || contains(uris(after.Results), "kb://t/limits") {
		t.Fatalf("a withdrawn legacy item: %+v %v", after.Results, err)
	}
}

// 34-A: concurrent reads are safe and deterministic, and a withdrawal that has
// committed is seen by every read that starts after it. Barriers, not sleeps.
func Test34AConcurrentReadsAreDeterministicAndSeeAWithdrawal(t *testing.T) {
	r := newRig(t)
	r.install(ledgerPair())
	e := r.engine(retrieval.ModeSections)
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	ctx := context.Background()
	wave := func(want bool) {
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make(chan string, workers)
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				b, err := e.Context(ctx, src, retrieval.ContextRequest{Query: "ledger retry"})
				if err != nil {
					errs <- err
					return
				}
				var got []string
				for _, it := range b.Items {
					got = append(got, it.URI+"#"+it.SectionID)
				}
				results <- join(got)
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		var first string
		for got := range results {
			if first == "" {
				first = got
			}
			if got != first {
				t.Fatalf("concurrent reads disagree: %s vs %s", got, first)
			}
			if has := contains(splitBundle(got), "kb://t/bad"); has != want {
				t.Fatalf("withdrawn item present=%v, want %v: %s", has, want, got)
			}
		}
	}
	wave(true)
	r.withdraw("kb://t/bad")
	wave(false)
}

func splitBundle(joined string) []string {
	var uris []string
	for _, part := range splitComma(joined) {
		for i := 0; i < len(part); i++ {
			if part[i] == '#' {
				uris = append(uris, part[:i])
				break
			}
		}
	}
	return uris
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
