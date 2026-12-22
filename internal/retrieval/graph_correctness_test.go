package retrieval_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
)

// openConflict records an open claim conflict of the active release.
func (r *rig) openConflict(releaseID string, uris ...string) {
	r.t.Helper()
	r.exec(`INSERT INTO claim_conflicts(workspace_id,id,signature,identity_key,entity,predicate,status,resolution,reason_code,claim_ids,knowledge_uris,policy_version,first_release_id,last_release_id)
		VALUES($1,gen_random_uuid(),repeat('a',64),repeat('b',64),'ledger','limit','open','escalated','equal-authority',
		       ARRAY[gen_random_uuid(),gen_random_uuid()],$2,'v',$3,$3)`, r.ws, uris, releaseID)
}

// headingsOf lists the headings a bundle holds of one item with one reason.
func headingsOf(b retrieval.ContextBundle, uri, reason string) []string {
	var out []string
	for _, it := range b.Items {
		if it.URI == uri && it.Reason == reason {
			out = append(out, it.HeadingPath)
		}
	}
	return out
}

func (r *rig) context(cfg retrieval.GraphConfig, query string) retrieval.ContextBundle {
	r.t.Helper()
	e := graphEngine(0)
	e.Config.Graph = cfg
	b, err := e.Context(r.t.Context(), retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws), retrieval.ContextRequest{Query: query, TokenBudget: 4000})
	if err != nil {
		r.t.Fatal(err)
	}
	return b
}

// An item in an open claim conflict is marked, and the bundle says
// conflicting, however the item entered it. The query matches neither item of
// the conflict: one is a neighbour, the other a followed skill link.
func TestConflictIsSurfacedOnRelatedAndReferencedItems(t *testing.T) {
	r := newRig(t)
	release, _ := r.install(relationalTree())
	r.openConflict(release, "kb://t/fields", "kb://t/skills/redrive")
	for name, tc := range map[string]struct {
		cfg    retrieval.GraphConfig
		uri    string
		reason string
	}{
		"related":    {retrieval.GraphConfig{Weight: 1}, "kb://t/fields", retrieval.ReasonRelated},
		"referenced": {retrieval.GraphConfig{}, "kb://t/skills/redrive", retrieval.ReasonReferenced},
	} {
		b := r.context(tc.cfg, "ledger replay order")
		if reasons(b)[tc.uri] != tc.reason {
			t.Fatalf("%s: %v", name, reasons(b))
		}
		if b.Status != retrieval.StatusConflicting || !contains(b.Warnings, "open-conflict:"+tc.uri) {
			t.Errorf("%s: status %s warnings %v", name, b.Status, b.Warnings)
		}
	}
}

// A page links to many others. The links of the section the agent reads come
// before those of sections it does not, whatever the targets are called.
func TestExpansionPrefersLinksOfTheSectionTheAgentReads(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md": page("Operations hub", owned, "# Staffing\n\nRosters are in [aaa](aaa.md) and [bbb](bbb.md).\n\n"+
			"# Chargeback\n\nA chargeback dispute follows [the procedure](zzz.md)."),
		"aaa.md": page("Aaa", owned, "Alpha words."), "bbb.md": page("Bbb", owned, "Bravo words."), "zzz.md": page("Zzz", owned, "Zulu words."),
	})
	b := r.context(retrieval.GraphConfig{Weight: 1, MaxRelated: 1}, "chargeback dispute")
	if got := reasons(b); got["kb://t/zzz"] != retrieval.ReasonRelated || got["kb://t/aaa"] != "" {
		t.Fatalf("related %v", got)
	}
}

// At depth 2 a page the match links to comes before a page two links away.
func TestExpansionPrefersTheNearerPage(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md":  page("Ledger hub", owned, "The ledger hub reads [mid](zmid.md)."),
		"zmid.md": page("Mid", owned, "Mid words, then [far](afar.md)."),
		"afar.md": page("Far", owned, "Far words."),
	})
	b := r.context(retrieval.GraphConfig{Weight: 1, Depth: 2, MaxRelated: 1}, "ledger hub")
	if got := reasons(b); got["kb://t/zmid"] != retrieval.ReasonRelated || got["kb://t/afar"] != "" {
		t.Fatalf("related %v", got)
	}
}

// Two pages match, and one links to a named section of the other that does
// not match. That section is what the reviewer pointed at, so it is brought
// although its page is already a match.
func TestExpansionBringsALinkedSectionOfAnotherMatch(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"pay.md":   page("Payout run", owned, "The payout run stops on error. Then see [recovery](steps.md#recovery)."),
		"steps.md": page("Steps", owned, "# Start\n\nStart the payout run at noon.\n\n# Other\n\nOscar words.\n\n# Recovery\n\nRomeo words."),
	})
	b := r.context(retrieval.GraphConfig{Weight: 1}, "payout run")
	if got := headingsOf(b, "kb://t/steps", retrieval.ReasonRelated); !slices.Equal(got, []string{"Recovery"}) {
		t.Fatalf("steps related %v in %v", got, reasons(b))
	}
}

// Without expansion, a link to a skill still brings the step it names, not
// the skill's opening.
func TestReferencedSkillBringsTheLinkedSection(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"run.md": page("Payout run", owned, "When the payout run stops, [roll back](skills/fix/SKILL.md#roll-back)."),
		"skills/fix/SKILL.md": "---\nname: fix\ndescription: Fix it. Use when stopped.\n---\n\n# Prepare\n\nPapa words.\n\n# Check\n\nCharlie words.\n\n" +
			"# Wait\n\nWhiskey words.\n\n# Apply\n\nAlpha words.\n\n# Roll back\n\nRomeo words.\n",
	})
	b := r.context(retrieval.GraphConfig{}, "payout run")
	if got := headingsOf(b, "kb://t/skills/fix", retrieval.ReasonReferenced); !slices.Equal(got, []string{"Roll back"}) {
		t.Fatalf("skill sections %v", got)
	}
}

// A page that links to more skills than a bundle follows keeps the first ones
// it names, not the first in the alphabet, and a link shown as an example in
// code is not followed.
func TestReferencesKeepDocumentOrder(t *testing.T) {
	r := newRig(t)
	files := map[string]string{}
	skill := func(name string) {
		files["skills/"+name+"/SKILL.md"] = fmt.Sprintf("---\nname: %s\ndescription: Do %s. Use when asked.\n---\n\n# %s\n\nOnly %s words.\n", name, name, name, name)
	}
	var body strings.Builder
	body.WriteString("The payout run uses ")
	names := []string{"zulu"}
	for i := range 9 {
		names = append(names, fmt.Sprintf("m%d", i))
	}
	for _, n := range names {
		skill(n)
		fmt.Fprintf(&body, "[%s](skills/%s/SKILL.md) ", n, n)
	}
	skill("decoy")
	files["run.md"] = page("Payout run", owned, "Link like `[x](skills/decoy/SKILL.md)`. "+body.String())
	r.install(files)
	got := reasons(r.context(retrieval.GraphConfig{}, "payout run"))
	if got["kb://t/skills/zulu"] != retrieval.ReasonReferenced || got["kb://t/skills/decoy"] != "" {
		t.Fatalf("referenced %v", got)
	}
}

// A page that only the vector pool found reports its open conflict too.
func TestConflictIsSurfacedOnAVectorOnlyMatch(t *testing.T) {
	r := newRig(t)
	release, _ := r.install(vectorTree())
	r.openConflict(release, "kb://t/limits", "kb://t/rate")
	src := retrieval.PublishedSource(r.reader(retrieval.DefaultConfig()), r.ws)
	e := vectorEngine(newFake(), "workspace-shareable-v1", false)
	if _, _, err := e.EmbedPending(t.Context(), src, 100); err != nil {
		t.Fatal(err)
	}
	b, err := e.Context(t.Context(), src, retrieval.ContextRequest{Query: "ceiling for consumer transfers per day"})
	if err != nil || len(b.Items) == 0 || b.Items[0].URI != "kb://t/limits" {
		t.Fatalf("%+v %v", b, err)
	}
	if b.Status != retrieval.StatusConflicting || !contains(b.Warnings, "open-conflict:kb://t/limits") {
		t.Fatalf("status %s warnings %v", b.Status, b.Warnings)
	}
}

// The rule holds for a section that matched weakly, next to a strong one of
// the same page: the agent reads it, so its links still come first.
func TestExpansionPrefersLinksOfAWeakMatchOverUnreadSections(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md": page("Operations hub", owned, "# Chargeback dispute window\n\nA chargeback dispute window is open for the chargeback dispute.\n\n"+
			"# Staffing\n\nRosters are in [aaa](aaa.md).\n\n"+
			"# Archive\n\nOscar words, papa words, quebec words, romeo words, sierra words. An old chargeback dispute is in [the box](zzz.md)."),
		"aaa.md": page("Aaa", owned, "Alpha words."), "zzz.md": page("Zzz", owned, "Zulu words."),
	})
	b := r.context(retrieval.GraphConfig{Weight: 1, MaxRelated: 1}, "chargeback dispute window")
	if got := headingsOf(b, "kb://t/hub", retrieval.ReasonMatch); !slices.Contains(got, "Archive") || slices.Contains(got, "Staffing") {
		t.Fatalf("the case needs the weak section and not the unread one: %v", got)
	}
	if got := reasons(b); got["kb://t/zzz"] != retrieval.ReasonRelated || got["kb://t/aaa"] != "" {
		t.Fatalf("related %v", got)
	}
}

// Nearness and visibility are an order, not a bonus the query words of a
// target can outweigh.
func TestExpansionOrderIsNotOutweighed(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"hub.md":     page("Ledger hub", owned, "# Ledger hub replay\n\nThe ledger hub replay reads [mid](zmid.md).\n\n# Staffing\n\nRosters are in [direct](zdirect.md)."),
		"zmid.md":    page("Mid", owned, "Mid words, then [far](afar.md)."),
		"zdirect.md": page("Direct", owned, "Direct words about the ledger."),
		"afar.md":    page("Far", owned, "Far words about the ledger."),
	})
	b := r.context(retrieval.GraphConfig{Weight: 1, Depth: 2}, "ledger hub replay")
	var got []string
	for _, it := range b.Items {
		if it.Reason == retrieval.ReasonRelated {
			got = append(got, it.URI)
		}
	}
	if !slices.Equal(got, []string{"kb://t/zmid", "kb://t/zdirect", "kb://t/afar"}) {
		t.Fatalf("related %v", got)
	}
}

// A page keeps its link definitions at its end, in a section the bundle does
// not hold, and links a skill twice, once to the step that matters.
func TestReferencesReadTheDefinitionsOfThePage(t *testing.T) {
	r := newRig(t)
	r.install(map[string]string{
		"run.md": page("Payout run", owned, "# Payout run\n\nWhen the payout run stops, use [the skill][fix], then [roll back][back].\n\n# Filing\n\nOscar words.\n\n"+
			"[fix]: skills/fix/SKILL.md\n[back]: skills/fix/SKILL.md#roll-back\n"),
		"skills/fix/SKILL.md": "---\nname: fix\ndescription: Fix it. Use when stopped.\n---\n\n# Prepare\n\nPapa words.\n\n# Roll back\n\nRomeo words.\n",
	})
	b := r.context(retrieval.GraphConfig{}, "payout run stops")
	if got := headingsOf(b, "kb://t/run", retrieval.ReasonMatch); slices.Contains(got, "Filing") {
		t.Fatalf("the case needs the definitions outside the bundle: %v", got)
	}
	if got := headingsOf(b, "kb://t/skills/fix", retrieval.ReasonReferenced); !slices.Equal(got, []string{"Roll back"}) {
		t.Fatalf("skill sections %v", got)
	}
}
