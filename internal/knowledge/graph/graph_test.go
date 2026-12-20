package graph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/graph"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no caller")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// bankingPolicy is the claim pattern of examples/banking/config.yaml.
func bankingPolicy(t *testing.T, stop ...string) lifecycle.Policy {
	t.Helper()
	pol := lifecycle.Policy{Patterns: []lifecycle.ClaimPattern{{
		ID: "movement-dedupe-key", Predicate: "dedupe-key", Subject: "movement-lifecycle-events",
		Pattern: "deduplicate by `([A-Za-z0-9_]+)`",
	}}, GraphStopEntities: stop}
	if err := pol.Prepare(); err != nil {
		t.Fatal(err)
	}
	return pol
}

func load(t *testing.T, root string) (*okf.Bundle, []*skills.Skill) {
	t.Helper()
	b, err := okf.Load(root, okf.Options{Now: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if !b.Conformant() {
		t.Fatalf("diagnostics: %+v", b.Diagnostics)
	}
	sk, err := skills.LoadTree(b.Root)
	if err != nil {
		t.Fatal(err)
	}
	return b, sk
}

// render prints edges in a stable, reviewable form: source ordinal kind
// target [section] [key prefix].
func render(g graph.Graph) []string {
	var out []string
	for src, es := range g.Edges {
		for _, e := range es {
			line := fmt.Sprintf("%s %d %s %s", src, e.Ordinal, e.Kind, e.Target)
			if e.SectionID != "" {
				line += " section"
			}
			if e.KeyDigest != "" {
				line += " key"
			}
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

// The banking fixture yields exactly the edges a reviewer can see in Git: the
// concept's links to its skill (implements) and to the Avro field page
// (links-to), the superseded_by of the legacy page written on its successor,
// and the dedupe-key claim the concept and the skill both make about the same
// entity. The skill's link to references/topic.md is not an item and makes
// no edge.
func TestDeriveBankingFixture(t *testing.T) {
	b, sk := load(t, filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge"))
	g := graph.Derive(b, sk, graph.Options{Lifecycle: bankingPolicy(t)})
	want := []string{
		"kb://banking/events/avro-runtime 0 supersedes kb://banking/events/legacy-json-wire",
		"kb://banking/events/movement-lifecycle 0 implements kb://banking/skills/movement-event-dedupe section",
		"kb://banking/events/movement-lifecycle 1 links-to kb://banking/events/movement-fields section",
		"kb://banking/events/movement-lifecycle 2 shares-entity kb://banking/events/movement-lifecycle key",
		"kb://banking/skills/movement-event-dedupe 0 shares-entity kb://banking/skills/movement-event-dedupe key",
	}
	if got := render(g); !slices.Equal(got, want) {
		t.Fatalf("edges:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	a := g.Edges["kb://banking/events/movement-lifecycle"][2].KeyDigest
	s := g.Edges["kb://banking/skills/movement-event-dedupe"][0].KeyDigest
	if a != s || len(a) != 64 || strings.Contains(a, "movement") {
		t.Fatalf("shares-entity keys %q %q", a, s)
	}
	if len(g.Dropped) != 0 {
		t.Fatalf("dropped %v", g.Dropped)
	}
	// The same tree gives the same edges: the derivation is pure.
	if again := render(graph.Derive(b, sk, graph.Options{Lifecycle: bankingPolicy(t)})); !slices.Equal(again, render(g)) {
		t.Fatal("derivation is not deterministic")
	}
	// A stop-listed entity makes no shares-entity edge.
	stopped := graph.Derive(b, sk, graph.Options{Lifecycle: bankingPolicy(t, "Movement-Lifecycle-Events")})
	for _, line := range render(stopped) {
		if strings.Contains(line, "shares-entity") {
			t.Fatalf("stop-listed entity made an edge: %s", line)
		}
	}
}

// The retrieval corpus relates the movement concept to the data-access page
// through the contract's entity: a contract claim and a pattern claim about
// the same (domain, entity).
func TestDeriveRetrievalCorpusContractEntity(t *testing.T) {
	b, sk := load(t, filepath.Join(repoRoot(t), "examples/banking/tests/retrieval-corpus"))
	g := graph.Derive(b, sk, graph.Options{Lifecycle: bankingPolicy(t)})
	key := func(uri string) string {
		for _, e := range g.Edges[uri] {
			if e.Kind == graph.KindSharesEntity {
				return e.KeyDigest
			}
		}
		return ""
	}
	if k := key("kb://bench/events/movement-query"); k == "" || k != key("kb://bench/events/movement-lifecycle") || k != graph.KeyDigest("events", "movement-lifecycle-events") {
		t.Fatalf("contract and concept do not share the entity key: %v", render(g))
	}
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func page(title, body string, extra ...string) string {
	return "---\ntype: Reference\ntitle: " + title + "\nstatus: stable\n" + strings.Join(extra, "") + "---\n\n" + body + "\n"
}

const bundleIndex = "---\nokf_version: \"0.3\"\ntitle: T\ndescription: D\nlicense: Apache-2.0\nx-akf-uri-prefix: kb://t\n---\n\n# T\n"

const contractPage = `---
type: DataAccess
title: Read orders
status: stable
sources:
  - id: src
    resource: https://github.com/acme/contracts/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/a.avsc
data_access:
  schema_version: 1
  id: orders
  domain: shop
  owner: shop-team
  provider: kafka
  source_ref: {connection_id: contracts, resource_id: orders-v1}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: orders-read
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {id: {type: string}}, additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: a.avsc, revision: 8e6680d683ac728f0f089bd60e4a96576ab4ed45, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [src]
  last_reviewed: 2026-11-24
  review_due: 2036-11-24
---

# Query

Query the pinned source.
`

// Every link rule, one case each: a URL, a link out of the bundle, a link to a
// file that does not exist, a link to a Markdown file that is not an item, a
// self-link and a repeated link make no edge; a link to a data-access page is
// reads, a skill's link to a concept is implements.
func TestDeriveLinkRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"index.md": bundleIndex,
		"a.md": page("A", "# One\n\nSee [b](b.md), [b again](./b.md#top), [web](https://example.com/b.md), [out](../outside.md),\n"+
			"[gone](missing.md), [notes](notes.md), [self](a.md) and [orders](/data/orders.md).\n\n# Two\n\nThe [skill](skills/s/SKILL.md)."),
		"b.md":                     page("B", "Back to [a](a.md)."),
		"notes.md":                 "no frontmatter, so not a concept\n",
		"data/orders.md":           contractPage,
		"skills/s/SKILL.md":        "---\nname: s\ndescription: A skill. Use when testing.\n---\n\n# Procedure\n\nRead [a](../../a.md) and [ref](references/r.md).\n",
		"skills/s/references/r.md": "plain\n",
	})
	b, sk := load(t, root)
	g := graph.Derive(b, sk, graph.Options{})
	want := []string{
		"kb://t/a 0 links-to kb://t/b section",
		"kb://t/a 1 reads kb://t/data/orders section",
		"kb://t/a 2 implements kb://t/skills/s section",
		"kb://t/b 0 links-to kb://t/a section",
		"kb://t/skills/s 0 implements kb://t/a section",
	}
	if got := render(g); !slices.Equal(got, want) {
		t.Fatalf("edges:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	es := g.Edges["kb://t/a"]
	if es[0].SectionID == es[2].SectionID || !strings.HasPrefix(es[0].SectionID, "s0-") || !strings.HasPrefix(es[2].SectionID, "s1-") {
		t.Fatalf("section ids %q %q", es[0].SectionID, es[2].SectionID)
	}
}

// One page with more links than the cap keeps the first MaxEdgesPerItem in
// the order they appear and counts the rest.
func TestDeriveCapsEdgesPerItem(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{"index.md": bundleIndex}
	var body strings.Builder
	n := graph.MaxEdgesPerItem + 6
	for i := range n {
		files[fmt.Sprintf("p%03d.md", i)] = page(fmt.Sprintf("P%d", i), "x")
		fmt.Fprintf(&body, "[p](p%03d.md)\n", i)
	}
	files["hub.md"] = page("Hub", body.String())
	write(t, root, files)
	b, sk := load(t, root)
	g := graph.Derive(b, sk, graph.Options{})
	es := g.Edges["kb://t/hub"]
	if len(es) != graph.MaxEdgesPerItem || g.Dropped["kb://t/hub"] != 6 {
		t.Fatalf("kept %d dropped %d", len(es), g.Dropped["kb://t/hub"])
	}
	for i, e := range es {
		if e.Ordinal != i || e.Target != fmt.Sprintf("kb://t/p%03d", i) {
			t.Fatalf("edge %d: %+v", i, e)
		}
	}
}

// supersedes is written on the successor from either side of the reference,
// and a reference to something that is not an item makes no edge.
func TestDeriveSupersedes(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"index.md": bundleIndex,
		"old.md":   "---\ntype: Reference\ntitle: Old\nstatus: deprecated\nsuperseded_by: /new.md\n---\n\nold\n",
		"older.md": "---\ntype: Reference\ntitle: Older\nstatus: deprecated\nsuperseded_by: kb://t/missing\n---\n\nolder\n",
		"new.md":   page("New", "new", "x-akf-supersedes: [kb://t/older]\n"),
	})
	b, sk := load(t, root)
	got := render(graph.Derive(b, sk, graph.Options{}))
	want := []string{
		"kb://t/new 0 supersedes kb://t/old",
		"kb://t/new 1 supersedes kb://t/older",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("edges %v", got)
	}
}

// A claim a model proposed is a lead without authority: it makes no entity
// key, so it cannot relate two items. Deterministic origins do.
func TestEntityKeysIgnoreModelClaims(t *testing.T) {
	cs := []claims.KnowledgeClaim{
		{Domain: "d", Entity: "e1", Origin: claims.OriginModel},
		{Domain: "d", Entity: "e2", Origin: claims.OriginPattern},
		{Domain: "d", Entity: "e2", Origin: claims.OriginDeclared},
		{Domain: "d", Entity: "e3", Origin: claims.OriginContract},
		{Domain: "d", Entity: "", Origin: claims.OriginContract},
		{Domain: "d", Entity: "customer", Origin: claims.OriginDeclared},
	}
	got := graph.EntityKeys(cs, map[string]bool{"customer": true})
	want := []string{graph.KeyDigest("d", "e2"), graph.KeyDigest("d", "e3")}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("keys %v want %v", got, want)
	}
	if slices.Contains(got, graph.KeyDigest("d", "e1")) {
		t.Fatal("a model claim made an entity key")
	}
	for _, k := range graph.Kinds {
		if !graph.ValidKind(k) {
			t.Fatalf("kind %s", k)
		}
	}
	if graph.ValidKind("related") {
		t.Fatal("unknown kind accepted")
	}
}

// A link's fragment names the section of the target it points at. It is
// resolved against the target's own sections, so two links to different
// headings of one page are two edges (at most MaxFragmentsPerTarget) and two
// links to the same heading are one. A fragment no heading has, and a link
// with none, point at the page.
func TestDeriveLinkFragments(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"index.md": bundleIndex,
		"a.md": page("A", "# One\n\nSee [early](b.md#early-cutoff), [late](b.md#Late-Cutoff), [late again](./b.md#late-cutoff),\n"+
			"[page](b.md), [nowhere](b.md#nowhere), [third](b.md#holiday-cutoff), [skill step](skills/s/SKILL.md#procedure) and [web](https://example.com/b.md#late-cutoff)."),
		"b.md":              page("B", "# Early cutoff\n\nAlpha.\n\n# Late cutoff\n\nBravo.\n\n# Holiday cutoff\n\nCharlie.\n"),
		"skills/s/SKILL.md": "---\nname: s\ndescription: A skill. Use when testing.\n---\n\n# Procedure\n\n1. Do it.\n",
	})
	b, sk := load(t, root)
	g := graph.Derive(b, sk, graph.Options{})
	type got struct{ kind, target, at string }
	var edges []got
	for _, e := range g.Edges["kb://t/a"] {
		at := e.TargetSection
		if at != "" {
			at = at[:3]
		}
		edges = append(edges, got{e.Kind, e.Target, at})
	}
	want := []got{
		{"links-to", "kb://t/b", "s0-"},
		{"links-to", "kb://t/b", "s1-"},
		{"links-to", "kb://t/b", ""},
		{"implements", "kb://t/skills/s", "s0-"},
	}
	if !slices.Equal(edges, want) {
		t.Fatalf("edges %+v, want %+v", edges, want)
	}
	// A third heading of the same page is past MaxFragmentsPerTarget, and the
	// fragment that names no heading is counted.
	if graph.MaxFragmentsPerTarget != 2 || g.Unresolved["kb://t/a"] != 1 || len(g.Unresolved) != 1 {
		t.Fatalf("unresolved %v", g.Unresolved)
	}
	// The stored section is the one the index writes for the target.
	if id := g.Edges["kb://t/a"][1].TargetSection; len(id) != len("s1-")+12 {
		t.Fatalf("target section %q", id)
	}
	// No edge that is not a link carries a target section.
	for _, es := range g.Edges {
		for _, e := range es {
			if e.TargetSection != "" && (e.Kind == graph.KindSharesEntity || e.Kind == graph.KindSupersedes) {
				t.Fatalf("%+v", e)
			}
		}
	}
}
