package lifecycle_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func load(t *testing.T, files map[string]string) *okf.Bundle {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := okf.Load(root, okf.Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func doc(extra string) string {
	return "---\ntype: Note\ntitle: T\nstatus: stable\n" + extra + "---\n\nBody text.\n"
}

func items(b *okf.Bundle, newPaths ...string) []lifecycle.Item {
	fresh := map[string]bool{}
	for _, p := range newPaths {
		fresh[p] = true
	}
	var out []lifecycle.Item
	for _, c := range b.Concepts {
		uri := "kb://t/" + c.ID
		out = append(out, lifecycle.Item{Path: c.Path, URI: uri, New: fresh[c.Path], Meta: lifecycle.FromConcept(c, uri), Concept: c})
	}
	return out
}

func codes(f []lifecycle.Finding) map[string]okf.Severity {
	out := map[string]okf.Severity{}
	for _, x := range f {
		out[x.Path+":"+x.Code] = x.Severity
	}
	return out
}

// 33-E: the extension fields are optional, namespaced and do not change OKF v0.3
// conformance. A bundle that has none loads exactly as before.
func Test33EOKFCompatibilityIsKept(t *testing.T) {
	b := load(t, map[string]string{
		"legacy.md": doc(""),
		"new.md": doc("x-akf-owner: team-a\nx-akf-domain: payments\nx-akf-entity: ledger\nx-akf-scope: workspace\nx-akf-valid-from: 2026-01-01\n" +
			"x-akf-valid-until: 2027-01-01\nx-akf-review-due: 2026-09-01\nx-akf-supersedes: [legacy]\n"),
	})
	if !b.Conformant() {
		t.Fatalf("diagnostics: %+v", b.Diagnostics)
	}
	var legacy, fresh lifecycle.Metadata
	for _, c := range b.Concepts {
		m := lifecycle.FromConcept(c, "kb://t/"+c.ID)
		if c.Path == "legacy.md" {
			legacy = m
		} else {
			fresh = m
		}
	}
	if legacy.Present || legacy.Owner != "" || legacy.Scope != lifecycle.ScopeWorkspace || len(legacy.Problems) != 0 {
		t.Fatalf("legacy: %+v", legacy)
	}
	if fresh.Owner != "team-a" || fresh.Entity != "ledger" || fresh.ValidFrom == nil || fresh.ValidUntil == nil || fresh.ReviewDue == nil || len(fresh.Supersedes) != 1 {
		t.Fatalf("new: %+v", fresh)
	}
}

// 33-E: invalid intervals, dangling and cyclic supersedes, a duplicate stable
// id and a malformed scope fail for every item. A missing owner fails a new
// item only when a policy is configured, and only warns for a legacy item.
func Test33EValidationFailsClosed(t *testing.T) {
	b := load(t, map[string]string{
		"interval.md":   doc("x-akf-owner: o\nx-akf-valid-from: 2026-05-01\nx-akf-valid-until: 2026-04-01\n"),
		"badtime.md":    doc("x-akf-owner: o\nx-akf-valid-until: next-tuesday\n"),
		"scope.md":      doc("x-akf-owner: o\nx-akf-scope: everyone!\n"),
		"dangling.md":   doc("x-akf-owner: o\nx-akf-supersedes: [missing]\n"),
		"cycle-a.md":    doc("x-akf-owner: o\nx-akf-supersedes: [cycle-b]\n"),
		"cycle-b.md":    doc("x-akf-owner: o\nx-akf-supersedes: [kb://t/cycle-a]\n"),
		"self.md":       doc("x-akf-owner: o\nx-akf-supersedes: [self.md]\n"),
		"dup-1.md":      doc("x-akf-owner: o\nx-akf-id: stable-1\n"),
		"dup-2.md":      doc("x-akf-owner: o\nx-akf-id: stable-1\n"),
		"ok.md":         doc("x-akf-owner: o\nx-akf-supersedes: [dup-1]\n"),
		"noowner.md":    doc(""),
		"oldnoowner.md": doc(""),
	})
	pol := lifecycle.Policy{Configured: true}
	got := codes(lifecycle.Check(items(b, "noowner.md"), lifecycle.CheckOptions{Policy: pol}))
	want := map[string]okf.Severity{
		"interval.md:invalid-interval": okf.SeverityError, "badtime.md:invalid-valid-until": okf.SeverityError, "scope.md:invalid-scope": okf.SeverityError,
		"dangling.md:dangling-supersedes": okf.SeverityError, "cycle-a.md:supersedes-cycle": okf.SeverityError, "cycle-b.md:supersedes-cycle": okf.SeverityError,
		"self.md:supersedes-cycle": okf.SeverityError, "dup-1.md:duplicate-id": okf.SeverityError, "dup-2.md:duplicate-id": okf.SeverityError,
		"noowner.md:owner-missing": okf.SeverityError, "oldnoowner.md:owner-missing": okf.SeverityWarning,
	}
	for k, sev := range want {
		if got[k] != sev {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], sev, got)
		}
	}
	for k := range got {
		if strings.HasPrefix(k, "ok.md") {
			t.Errorf("a valid item was flagged: %s", k)
		}
	}
	// Without a configured policy the owner finding is advisory for everyone.
	adv := codes(lifecycle.Check(items(b, "noowner.md"), lifecycle.CheckOptions{}))
	if adv["noowner.md:owner-missing"] != okf.SeverityWarning {
		t.Fatalf("unconfigured: %v", adv)
	}
	// A configured owner rule attributes an item that names none.
	pol.Owners = []lifecycle.OwnerRule{{Prefix: "no", Owner: "assigned"}}
	if c := codes(lifecycle.Check(items(b, "noowner.md"), lifecycle.CheckOptions{Policy: pol})); c["noowner.md:owner-missing"] != "" {
		t.Fatalf("owner rule ignored: %v", c)
	}
}

// 33-E: two items with one URI are refused, which is the duplicate stable URI.
func Test33EDuplicateURIIsRefused(t *testing.T) {
	a := lifecycle.Item{Path: "a.md", URI: "kb://t/same"}
	b := lifecycle.Item{Path: "b.md", URI: "kb://t/same", Skill: true}
	got := codes(lifecycle.Check([]lifecycle.Item{a, b}, lifecycle.CheckOptions{}))
	if got["a.md:duplicate-uri"] != okf.SeverityError || got["b.md:duplicate-uri"] != okf.SeverityError {
		t.Fatalf("%v", got)
	}
}

// 33-E: a declared claim needs a cited source for a new item, and with an
// authority check an authoritative one. The quote must be in the item.
func Test33EDeclaredClaimsNeedSources(t *testing.T) {
	claim := "x-akf-owner: o\nx-akf-claims:\n  - {predicate: dedupe-key, value: eventId, quote: Body text.}\n"
	b := load(t, map[string]string{
		"nosrc.md":     doc(claim),
		"secondary.md": doc(claim + "sources:\n  - resource: https://example.test/wiki\n"),
		"primary.md":   doc(claim + "sources:\n  - resource: https://example.test/contract\n"),
		"badquote.md":  doc("x-akf-owner: o\nx-akf-claims:\n  - {predicate: dedupe-key, value: eventId, quote: not here}\n"),
	})
	opt := lifecycle.CheckOptions{Policy: lifecycle.Policy{Configured: true}, Authoritative: func(r string) bool { return strings.HasSuffix(r, "/contract") }}
	got := codes(lifecycle.Check(items(b, "nosrc.md", "secondary.md", "primary.md", "badquote.md"), opt))
	if got["nosrc.md:claim-source-missing"] != okf.SeverityError || got["secondary.md:claim-authority-missing"] != okf.SeverityError ||
		got["badquote.md:claim-quote-missing"] != okf.SeverityError {
		t.Fatalf("%v", got)
	}
	for k := range got {
		if strings.HasPrefix(k, "primary.md") {
			t.Fatalf("authoritative claim flagged: %s", k)
		}
	}
}

func concept(t *testing.T, ext string) okf.Concept {
	t.Helper()
	c, diags, ok := okf.ParseConcept("n.md", []byte(doc(ext)), now)
	if !ok {
		t.Fatalf("not a concept: %+v", diags)
	}
	return c
}

// 33-C: last_reviewed is the newest human verification and nothing else. A
// machine confirmation, an indexing time and a curator edit do not set it.
func Test33CLastReviewedComesOnlyFromHumanVerification(t *testing.T) {
	human := concept(t, "generated: {by: \"agent:curator\", at: \"2026-01-01T00:00:00Z\"}\nverified:\n  - {by: \"human:ana\", at: \"2026-03-01T00:00:00Z\"}\n  - {by: \"machine:ci\", at: \"2026-05-01T00:00:00Z\"}\n")
	if got := lifecycle.LastHumanReview(human); got == nil || !got.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("human review = %v", got)
	}
	machine := concept(t, "verified: {by: \"machine:ci\", at: \"2026-05-01T00:00:00Z\"}\n")
	if got := lifecycle.LastHumanReview(machine); got != nil {
		t.Fatalf("machine confirmation counted as review: %v", got)
	}
	stale := concept(t, "generated: {by: \"agent:curator\", at: \"2026-04-01T00:00:00Z\"}\nverified: {by: \"human:ana\", at: \"2026-03-01T00:00:00Z\"}\n")
	if got := lifecycle.LastHumanReview(stale); got != nil {
		t.Fatalf("a review that predates the last edit counted: %v", got)
	}
	if got := lifecycle.LastHumanReview(concept(t, "")); got != nil {
		t.Fatalf("an unreviewed item has a review date: %v", got)
	}
}

func stored(t *testing.T, ext, itemType string, pol lifecycle.Policy) lifecycle.Stored {
	t.Helper()
	c := concept(t, ext)
	return lifecycle.BuildStored(c, lifecycle.FromConcept(c, "kb://t/n"), itemType, pol)
}

// 33-C: review due versus valid_until under the documented policy, with an
// injected clock. Ordinary guidance is served with a warning and then bounded;
// critical guidance is denied at the end of the review day; valid_until always
// wins when it is earlier.
func Test33CStalePolicyWithControlledTime(t *testing.T) {
	pol := lifecycle.Policy{Configured: true, DefaultOwner: "o", CriticalTypes: []string{"policy"}, OrdinaryMaxOverdue: 30 * 24 * time.Hour}
	ordinary := stored(t, "x-akf-review-due: 2026-06-10\n", "concept", pol)
	critical := stored(t, "x-akf-review-due: 2026-06-10\nx-akf-criticality: critical\n", "concept", pol)
	typed := stored(t, "x-akf-review-due: 2026-06-10\n", "policy", pol)
	if ordinary.Criticality != lifecycle.Standard || critical.Criticality != lifecycle.Critical {
		t.Fatalf("criticality %s %s", ordinary.Criticality, critical.Criticality)
	}
	endOfDay := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
	if critical.ServeUntil != endOfDay.Format(time.RFC3339) || ordinary.ServeUntil != endOfDay.Add(30*24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("serve_until: critical %s ordinary %s", critical.ServeUntil, ordinary.ServeUntil)
	}
	_ = typed
	if lifecycle.ReviewOverdue("2026-06-10", time.Date(2026, 6, 10, 23, 0, 0, 0, time.UTC)) || !lifecycle.ReviewOverdue("2026-06-10", endOfDay) {
		t.Fatal("overdue boundary")
	}
	early := stored(t, "x-akf-review-due: 2026-06-10\nx-akf-valid-until: 2026-06-05\nx-akf-criticality: critical\n", "concept", pol)
	if early.ServeUntil != "2026-06-05T00:00:00Z" {
		t.Fatalf("valid_until did not win: %s", early.ServeUntil)
	}
	notYet := stored(t, "x-akf-valid-from: 2026-07-01\n", "concept", pol)
	if notYet.ServeFrom != "2026-07-01T00:00:00Z" {
		t.Fatalf("serve_from %s", notYet.ServeFrom)
	}
	// A data-access page already expires on its contract window, so the review
	// date does not shorten it a second time.
	da := stored(t, "x-akf-review-due: 2026-06-10\n", "data-access", pol)
	if da.ServeUntil != "" || da.Criticality != lifecycle.Critical {
		t.Fatalf("data-access: %+v", da)
	}
	// A narrower or malformed scope is never workspace-served.
	narrow := stored(t, "x-akf-scope: team:risk\n", "concept", pol)
	bad := stored(t, "x-akf-scope: ???\n", "concept", pol)
	if narrow.Scope != "team:risk" || bad.Scope != lifecycle.ScopeUnknown {
		t.Fatalf("scopes %s %s", narrow.Scope, bad.Scope)
	}
	// A document can raise its own criticality and never lower it.
	if s := stored(t, "x-akf-criticality: standard\n", "data-access", pol); s.Criticality != lifecycle.Critical {
		t.Fatal("a document lowered its criticality")
	}
}

// The policy is validated, versioned and digest-stable. A rule that names no
// source, an expression without a capture group and a duplicate id are refused.
func Test33APolicyValidationAndVersion(t *testing.T) {
	good := lifecycle.Policy{Configured: true,
		Patterns:  []lifecycle.ClaimPattern{{ID: "p", Predicate: "status", Pattern: "status is `(\\w+)`"}},
		Authority: []lifecycle.AuthorityRule{{ID: "r", Domain: "d", Predicate: "status", Sources: []string{"s"}, Precedence: 10}}}
	if err := good.Prepare(); err != nil {
		t.Fatal(err)
	}
	again := good
	if good.Version() != again.Version() || len(good.Version()) != 16 {
		t.Fatal("version is not stable")
	}
	changed := good
	changed.Authority = []lifecycle.AuthorityRule{{ID: "r", Domain: "d", Predicate: "status", Sources: []string{"s"}, Precedence: 11}}
	if changed.Version() == good.Version() {
		t.Fatal("precedence change did not change the version")
	}
	for name, p := range map[string]lifecycle.Policy{
		"no capture":   {Patterns: []lifecycle.ClaimPattern{{ID: "p", Predicate: "status", Pattern: "status is \\w+"}}},
		"bad regexp":   {Patterns: []lifecycle.ClaimPattern{{ID: "p", Predicate: "status", Pattern: "("}}},
		"duplicate id": {Patterns: []lifecycle.ClaimPattern{{ID: "p", Predicate: "a", Pattern: "(a)"}, {ID: "p", Predicate: "b", Pattern: "(b)"}}},
		"no sources":   {Authority: []lifecycle.AuthorityRule{{ID: "r", Domain: "d", Predicate: "a", Precedence: 1}}},
		"no rank":      {Authority: []lifecycle.AuthorityRule{{ID: "r", Domain: "d", Predicate: "a", Sources: []string{"s"}}}},
		"bad owner":    {Owners: []lifecycle.OwnerRule{{Prefix: "../x", Owner: "o"}}},
	} {
		if err := p.Prepare(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The graph stop-list (ADR 0024) joins the version only when it is set, so a
// policy without one keeps the version every earlier release recorded, and
// it is validated like an entity name.
func TestGraphStopEntitiesVersionAndValidation(t *testing.T) {
	base := lifecycle.Policy{Configured: true, DefaultOwner: "o"}
	const unchanged = "the version of a policy without a stop-list"
	empty := base
	empty.GraphStopEntities = []string{}
	if base.Version() != empty.Version() {
		t.Fatal(unchanged + " changed")
	}
	a, b := base, base
	a.GraphStopEntities = []string{"Customer", "account"}
	b.GraphStopEntities = []string{"account", "customer"}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	if a.Version() == base.Version() || a.Version() != b.Version() {
		t.Fatal("the stop-list is not part of the version, or its order and case are")
	}
	bad := base
	bad.GraphStopEntities = []string{"no spaces allowed"}
	if err := bad.Prepare(); err == nil {
		t.Fatal("an invalid stop entity was accepted")
	}
}
