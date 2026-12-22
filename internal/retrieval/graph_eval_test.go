package retrieval_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// graphEval is examples/banking/tests/graph-cases.json: every knowledge edge
// a reviewer reads in the bundle, and what the context of a query must and
// must not hold. It checks correctness, not ranking quality: each case states
// one rule of ADR 0024, so the only passing score is all of them.
type graphEval struct {
	Version int         `json:"version"`
	Name    string      `json:"name"`
	Bundle  string      `json:"bundle"`
	Clock   time.Time   `json:"clock"`
	Edges   []graphEdge `json:"edges"`
	Cases   []graphCase `json:"cases"`
}

// graphEdge names an edge by the headings a reader sees. Section and
// ToSection are heading paths, empty where the edge has none.
type graphEdge struct {
	From      string `json:"from"`
	Section   string `json:"section"`
	Kind      string `json:"kind"`
	To        string `json:"to"`
	ToSection string `json:"to_section,omitempty"`
}

type graphCase struct {
	ID         string      `json:"id"`
	Guards     string      `json:"guards"`
	Query      string      `json:"query"`
	Expansion  bool        `json:"expansion"`
	Depth      int         `json:"depth"`
	MaxRelated int         `json:"max_related"`
	Want       []graphWant `json:"want"`
	Never      []string    `json:"never"`
	Status     string      `json:"status"`
}

type graphWant struct {
	URI      string `json:"uri"`
	Section  string `json:"section"`
	Reason   string `json:"reason"`
	EdgeKind string `json:"edge_kind,omitempty"`
	Seed     string `json:"seed,omitempty"`
}

func loadGraphEval(t *testing.T) (graphEval, string) {
	t.Helper()
	path := filepath.Join(repoRoot(t), "examples/banking/tests/graph-cases.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ev graphEval
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		t.Fatal(err)
	}
	if ev.Version != 1 || len(ev.Edges) == 0 || len(ev.Cases) == 0 || !ev.Clock.Equal(clock) {
		t.Fatalf("dataset %s: version %d, %d edges, %d cases, clock %s", ev.Name, ev.Version, len(ev.Edges), len(ev.Cases), ev.Clock)
	}
	return ev, filepath.Join(filepath.Dir(path), ev.Bundle)
}

// graphEvalRig publishes the bundle and runs the production claim scan over
// it, so the conflict in the bundle is one the factory found.
func graphEvalRig(t *testing.T, bundle string) *rig {
	t.Helper()
	r := newRig(t)
	r.pol = lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{{ID: "movement-dedupe-key", Predicate: "dedupe-key", Domain: "events",
		Subject: "movement-lifecycle-events", Pattern: "deduplicate by `([A-Za-z0-9_]+)`"}}}
	if err := r.pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	r.installDir(bundle)
	store := governance.Store{DB: r.app, Workspace: r.ws, Policy: r.pol, Now: func() time.Time { return clock }}
	if _, err := store.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r
}

// storedEdges reads the edges of the active release, with section ids turned
// into the headings of the sections they name.
func (r *rig) storedEdges() []graphEdge {
	r.t.Helper()
	var out []graphEdge
	if err := r.app.WithWorkspace(r.t.Context(), r.ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ki.uri, coalesce(s.heading_path, ''), e.kind, e.target_uri, coalesce(ts.heading_path, '')
			FROM knowledge_edges e
			JOIN knowledge_items ki ON (ki.workspace_id, ki.id) = (e.workspace_id, e.knowledge_item_id)
			JOIN workspaces w ON w.id = ki.workspace_id AND w.published_sha = ki.git_sha
			LEFT JOIN knowledge_sections s ON s.workspace_id = ki.workspace_id AND s.knowledge_item_id = ki.id AND s.section_id = e.section_id
			LEFT JOIN knowledge_items ti ON ti.workspace_id = ki.workspace_id AND ti.git_sha = ki.git_sha AND ti.uri = e.target_uri
			LEFT JOIN knowledge_sections ts ON ts.workspace_id = ti.workspace_id AND ts.knowledge_item_id = ti.id AND ts.section_id = e.target_section_id
			WHERE e.workspace_id = $1 ORDER BY ki.uri, e.ordinal`, r.ws)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[graphEdge])
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// misses says how a bundle differs from what the case wants, and how many of
// the wanted sections it holds.
func (c graphCase) misses(b retrieval.ContextBundle) (found int, problems []string) {
	for _, w := range c.Want {
		ok := false
		for i, it := range b.Items {
			ok = ok || (it.URI == w.URI && it.HeadingPath == w.Section && it.Reason == w.Reason &&
				b.Citations[i].EdgeKind == w.EdgeKind && b.Citations[i].SeedURI == w.Seed)
		}
		if ok {
			found++
		} else {
			problems = append(problems, fmt.Sprintf("lacks %s %q as %s %s from %s", w.URI, w.Section, w.Reason, w.EdgeKind, w.Seed))
		}
	}
	for _, it := range b.Items {
		if slices.Contains(c.Never, it.URI) {
			problems = append(problems, fmt.Sprintf("holds %s %q as %s", it.URI, it.HeadingPath, it.Reason))
		}
	}
	if b.Status != c.Status {
		problems = append(problems, fmt.Sprintf("status %s, want %s (warnings %v)", b.Status, c.Status, b.Warnings))
	}
	return found, problems
}

// The graph correctness evaluation: the stored edges are exactly the labelled
// ones (precision and recall 1), and the context of every case holds the
// sections a reviewer linked, for the reason the case gives, none it forbids,
// and an honest status. Run it with -v, or make demo-graph, for the report.
func TestGraphCorrectnessEval(t *testing.T) {
	ev, bundle := loadGraphEval(t)
	r := graphEvalRig(t, bundle)
	got := r.storedEdges()
	right := 0
	for _, e := range got {
		if slices.Contains(ev.Edges, e) {
			right++
		} else {
			t.Errorf("edge nobody can read in the bundle: %+v", e)
		}
	}
	for _, e := range ev.Edges {
		if !slices.Contains(got, e) {
			t.Errorf("edge missing: %+v", e)
		}
	}
	t.Logf("edges: %d stored, %d labelled, precision %d/%d, recall %d/%d", len(got), len(ev.Edges), right, len(got), right, len(ev.Edges))

	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	wanted, reached, without, passed := 0, 0, 0, 0
	for _, c := range ev.Cases {
		run := func(g retrieval.GraphConfig) retrieval.ContextBundle {
			e := graphEngine(0)
			e.Config.Graph = g
			if err := e.Config.Validate(); err != nil {
				t.Fatal(err)
			}
			b, err := e.Context(t.Context(), src, retrieval.ContextRequest{Query: c.Query, TokenBudget: 4000})
			if err != nil {
				t.Fatalf("%s: %v", c.ID, err)
			}
			return b
		}
		off := run(retrieval.GraphConfig{})
		b := off
		if c.Expansion {
			b = run(retrieval.GraphConfig{Weight: 1, Depth: c.Depth, MaxRelated: c.MaxRelated})
		}
		found, problems := c.misses(b)
		// Whether the section is there at all without expansion, whatever
		// the reason: what expansion adds.
		for _, w := range c.Want {
			if slices.ContainsFunc(off.Items, func(it retrieval.ContextItem) bool { return it.URI == w.URI && it.HeadingPath == w.Section }) {
				without++
			}
		}
		wanted += len(c.Want)
		reached += found
		verdict := "pass"
		if len(problems) > 0 {
			verdict = "FAIL"
			t.Errorf("%s (%s): %s", c.ID, c.Guards, strings.Join(problems, "; "))
		} else {
			passed++
		}
		t.Logf("%-4s %-30s %q -> %d sections, status %s", verdict, c.ID, c.Query, len(b.Items), b.Status)
		for i, it := range b.Items {
			t.Logf("       %-10s %-36s %q %s", it.Reason, it.URI, it.HeadingPath, b.Citations[i].EdgeKind)
		}
	}
	t.Logf("contexts: %d of %d cases pass, wanted sections %d of %d (%d of %d with expansion off)", passed, len(ev.Cases), reached, wanted, without, wanted)
}

// The labels refer to pages that exist, every edge kind and every case names
// what it guards, so the evaluation cannot pass by checking nothing.
func TestGraphEvalDatasetIsWellFormed(t *testing.T) {
	ev, bundle := loadGraphEval(t)
	exists := func(uri string) bool {
		rel := strings.TrimPrefix(uri, "kb://graph/")
		for _, p := range []string{rel + ".md", rel + "/SKILL.md"} {
			if _, err := os.Stat(filepath.Join(bundle, p)); err == nil {
				return true
			}
		}
		return false
	}
	kinds, ids := map[string]bool{}, map[string]bool{}
	for _, e := range ev.Edges {
		kinds[e.Kind] = true
		if !exists(e.From) || !exists(e.To) {
			t.Errorf("edge names a page that is not in the bundle: %+v", e)
		}
	}
	for _, k := range []string{"links-to", "implements", "reads", "supersedes", "shares-entity"} {
		if !kinds[k] {
			t.Errorf("no labelled %s edge", k)
		}
	}
	for _, c := range ev.Cases {
		if c.ID == "" || ids[c.ID] || c.Guards == "" || c.Query == "" || (len(c.Want) == 0 && c.Status != retrieval.StatusNoAnswer) {
			t.Errorf("case %q is incomplete or repeated", c.ID)
		}
		ids[c.ID] = true
		for _, w := range c.Want {
			if !exists(w.URI) || slices.Contains(c.Never, w.URI) {
				t.Errorf("%s: %s is missing from the bundle or also forbidden", c.ID, w.URI)
			}
		}
		for _, u := range c.Never {
			if !exists(u) {
				t.Errorf("%s forbids %s, which cannot appear", c.ID, u)
			}
		}
	}
}
