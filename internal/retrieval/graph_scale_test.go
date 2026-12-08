package retrieval_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// scaleWords is the vocabulary of the generated pages, so a query matches
// many sections, as a common term does in a real workspace.
var scaleWords = []string{"ledger", "settlement", "reconcile", "transfer", "account", "balance", "posting", "reversal",
	"clearing", "batch", "cutoff", "currency", "fee", "statement", "journal", "hold", "release", "audit", "limit", "queue"}

// ADR 0024 decision 6.4: context latency with expansion off and on, measured
// on 15,000 sections (3,000 items of five sections, each linking to three
// others), the ADR 0018 measurement size. Opt-in, because indexing takes a
// while:
//
//	AKF_GRAPH_SCALE=1 go test ./internal/retrieval -run '^TestGraphExpansionLatencyAtScale$' -count=1 -v
func TestGraphExpansionLatencyAtScale(t *testing.T) {
	if os.Getenv("AKF_GRAPH_SCALE") != "1" {
		t.Skip("set AKF_GRAPH_SCALE=1 to measure")
	}
	const items = 3000
	dir := t.TempDir()
	for i := range items {
		domain := fmt.Sprintf("d%02d", i%10)
		var body strings.Builder
		fmt.Fprintf(&body, "---\ntype: Reference\ntitle: Scale page %d\ndescription: Generated page %d for the latency measurement.\nstatus: stable\nx-akf-domain: %s\nx-akf-review-due: \"2027-06-01\"\ngenerated: { by: \"human:seed\", at: \"2026-10-01T00:00:00Z\" }\nverified: { by: \"human:seed\", at: \"2026-10-02T00:00:00Z\" }\n---\n", i, i, domain)
		for s := range 5 {
			fmt.Fprintf(&body, "\n# Part %d\n\n", s)
			for w := range 40 {
				body.WriteString(scaleWords[(i*7+s*3+w*w)%len(scaleWords)])
				body.WriteString(" ")
			}
			fmt.Fprintf(&body, "`scale_id_%d_%d`.\n", i, s)
			if s == 0 {
				fmt.Fprintf(&body, "Marker %s.\n", scaleMarker(i))
				for _, j := range []int{(i + 1) % items, (i + 7) % items, (i + 31) % items} {
					fmt.Fprintf(&body, "See [page %d](/d%02d/p%d.md).\n", j, j%10, j)
				}
			}
		}
		path := filepath.Join(dir, domain, fmt.Sprintf("p%d.md", i))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newRig(t)
	started := time.Now()
	r.installDir(dir)
	var sections, edges int
	if err := r.admin.WithWorkspace(t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM knowledge_sections WHERE workspace_id=$1), (SELECT count(*) FROM knowledge_edges WHERE workspace_id=$1)`, r.ws).Scan(&sections, &edges)
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("indexed %d sections and %d edges in %s", sections, edges, time.Since(started).Round(time.Millisecond))
	groups := map[string][]string{
		// broad: words in most sections, so matches fill the bundle.
		"broad": {"ledger settlement", "reconcile reversal", "clearing batch cutoff", "currency fee", "audit hold release"},
		// narrow: a word of one page, so neighbours have room.
		"narrow": {scaleMarker(17), scaleMarker(404), scaleMarker(1234), scaleMarker(2500), scaleMarker(2999)},
	}
	for _, g := range []struct {
		name string
		cfg  retrieval.GraphConfig
	}{{"off", retrieval.GraphConfig{}}, {"graph", graphCandidate}, {"graph-depth2", retrieval.GraphConfig{Weight: 1, Depth: 2, MaxRelated: 2}}} {
		cfg := retrieval.DefaultConfig()
		cfg.Mode = retrieval.ModeSections
		cfg.Graph = g.cfg
		e := retrieval.Engine{Config: cfg}
		src := retrieval.PublishedSource(r.reader(cfg), r.ws)
		for _, group := range []string{"broad", "narrow"} {
			var lat []int64
			related := 0
			for round := range 3 {
				for _, q := range groups[group] {
					t0 := time.Now()
					b, err := e.Context(t.Context(), src, retrieval.ContextRequest{Query: q})
					if err != nil {
						t.Fatalf("%s %q: %v", g.name, q, err)
					}
					if round > 0 { // the first round warms the caches
						lat = append(lat, time.Since(t0).Microseconds())
						for _, it := range b.Items {
							if it.Reason == retrieval.ReasonRelated {
								related++
							}
						}
					}
				}
			}
			slices.Sort(lat)
			t.Logf("context %-12s %-6s n=%d p50=%dus p95=%dus related-sections=%d", g.name, group, len(lat), evaluations.Percentile(lat, 50), evaluations.Percentile(lat, 95), related)
		}
	}
}

// scaleMarker is a word only page i holds, spelled in letters so the text
// search parser keeps it whole.
func scaleMarker(i int) string {
	out := []byte("mk")
	for range 3 {
		out = append(out, byte('a'+i%26))
		i /= 26
	}
	return string(out)
}
