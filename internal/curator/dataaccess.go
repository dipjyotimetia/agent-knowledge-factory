package curator

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"gopkg.in/yaml.v3"
)

// DataAccessGate configures the data-access contract check that every proposal
// path shares (KF-32). A nil gate means the default policy and no registry.
type DataAccessGate struct {
	// Registry is a snapshot of the source registry. The publication gate
	// supplies it. A proposal that is checked without one is still refused for
	// invalid structure, forbidden content and ungrounded values.
	Registry dataaccess.Registry
	Policy   dataaccess.Policy
}

// Violation codes of the data-access check. None is fatal: a revision may fix
// them.
const (
	CodeContractInvalid     = "data-access-invalid"
	CodeContractUngrounded  = "data-access-ungrounded"
	CodeContractType        = "data-access-type"
	CodeContractDowngrade   = "data-access-downgrade"
	CodeContractUnstructure = "data-access-unstructured"
	CodeContractDuplicate   = "data-access-duplicate-id"
)

var safeCode = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// checkDataAccess applies the contract rules to the files an edit set
// produces. quotesByEdit holds, per edit, the verified authoritative quotes of
// the claims the edit cites. It is the data-access arm of GroundEdits and runs
// for every proposal path: the deterministic synthesizer, the model, the
// legacy adapter and human manual edits.
func checkDataAccess(env GroundEnv, edits []Edit, quotesByEdit [][]string) *Violation {
	gate := env.DataAccess
	var reg dataaccess.Registry
	pol := dataaccess.Policy{}
	if gate != nil {
		reg, pol = gate.Registry, gate.Policy
	}
	result, quotes := applyEditSet(env.Files, edits, quotesByEdit)
	paths := make([]string, 0, len(result))
	for p := range result {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		text := result[p]
		_, hasBlock, _ := blockPresence(text)
		concept, _, isConcept := okf.ParseConcept(p, []byte(text), pol.Now)
		isDA := isConcept && dataaccess.IsDataAccess(concept)
		base, existed := env.Files[p]
		_, baseBlock, _ := blockPresence(base)
		switch {
		case hasBlock && !isDA:
			return violate(CodeContractType, "a data_access block is only valid on a DataAccess concept")
		case isDA && !hasBlock && existed && baseBlock:
			return violate(CodeContractDowngrade, "an edit removes the structured contract from a data-access page")
		case isDA && !hasBlock:
			return violate(CodeContractUnstructure, "a data-access page must carry a structured data_access contract")
		case !isDA || !hasBlock:
			continue
		}
		if existed && baseBlock && sameBlock(base, text) {
			continue // the contract is untouched: an unrelated edit does not re-judge it
		}
		contract, _, findings := dataaccess.CheckConcept(concept, reg, pol)
		for _, f := range dataaccess.Errors(findings) {
			code := "unknown"
			if safeCode.MatchString(f.Code) {
				code = f.Code
			}
			return violate(CodeContractInvalid, "%s at %s", code, f.Path)
		}
		var previous *dataaccess.Contract
		if existed && baseBlock {
			if prior, _, ok := okf.ParseConcept(p, []byte(base), pol.Now); ok {
				if c, has, f := dataaccess.FromConcept(prior); has && len(f) == 0 {
					previous = &c
				}
			}
		}
		if missing := contract.Ungrounded(quotes[p], previous); len(missing) > 0 {
			return violate(CodeContractUngrounded, "%d value(s) are not in a cited authoritative quote, first at %s", len(missing), missing[0])
		}
	}
	return duplicateContractIDs(env.Files, result, pol)
}

func sameBlock(a, b string) bool {
	as, ae, aok := dataaccess.Block(a, dataaccess.FrontmatterKey)
	bs, be, bok := dataaccess.Block(b, dataaccess.FrontmatterKey)
	return aok && bok && a[as:ae] == b[bs:be]
}

// blockPresence reports whether a document has a data_access frontmatter block.
func blockPresence(text string) (start int, has bool, end int) {
	s, e, ok := dataaccess.Block(text, dataaccess.FrontmatterKey)
	return s, ok, e
}

// duplicateContractIDs refuses a tree in which two files declare one contract
// id. Only files that mention data_access are parsed.
func duplicateContractIDs(base, changed map[string]string, pol dataaccess.Policy) *Violation {
	final := map[string]string{}
	for p, text := range base {
		final[p] = text
	}
	for p, text := range changed {
		final[p] = text
	}
	paths := make([]string, 0, len(final))
	for p, text := range final {
		if strings.HasSuffix(p, ".md") && strings.Contains(text, dataaccess.FrontmatterKey+":") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	owner := map[string]string{}
	for _, p := range paths {
		concept, _, ok := okf.ParseConcept(p, []byte(final[p]), pol.Now)
		if !ok || !dataaccess.IsDataAccess(concept) {
			continue
		}
		contract, has, findings := dataaccess.FromConcept(concept)
		if !has || len(findings) > 0 || contract.ID == "" {
			continue
		}
		if prior, dup := owner[contract.ID]; dup && prior != p {
			return violate(CodeContractDuplicate, "two files declare one contract id")
		}
		owner[contract.ID] = p
	}
	return nil
}

// applyEditSet returns the final text of every file the edits touch, and the
// verified quotes that support each of those files.
func applyEditSet(files map[string]string, edits []Edit, quotesByEdit [][]string) (map[string]string, map[string][]string) {
	byPath := map[string][]Edit{}
	quotes := map[string][]string{}
	for i, e := range edits {
		byPath[e.Path] = append(byPath[e.Path], e)
		if i < len(quotesByEdit) {
			quotes[e.Path] = append(quotes[e.Path], quotesByEdit[i]...)
		}
	}
	out := map[string]string{}
	for p, list := range byPath {
		text, exists := files[p]
		type hunk struct {
			at  int
			old string
			new string
		}
		var hunks []hunk
		created := ""
		for _, e := range list {
			switch {
			case e.Old == "" && !exists:
				created = e.New
			case e.Old != "":
				hunks = append(hunks, hunk{strings.Index(text, e.Old), e.Old, e.New})
			}
		}
		if !exists {
			out[p] = created
			continue
		}
		sort.Slice(hunks, func(i, j int) bool { return hunks[i].at > hunks[j].at })
		for _, h := range hunks {
			if h.at >= 0 {
				text = text[:h.at] + h.new + text[h.at+len(h.old):]
			}
		}
		out[p] = text
	}
	return out, quotes
}

// ---- deterministic synthesis ----

// dataAccessReviewDays is how long a freshly written contract stays inside
// its review window.
const dataAccessReviewDays = 90

// synthesizeDataAccess turns a descriptor in authoritative evidence into a
// structured data-access page. A descriptor is a data_access mapping that an
// owner published in a pinned, registered source. The curator copies what the
// descriptor says and assigns only what the server decides (scope,
// classification, sources, review dates). It never invents a tool, a policy
// reference, a permission or a parameter: a descriptor that lacks one is not
// used and the curator abstains with a stable reason.
//
// It returns the reason it abstained, or "" when it wrote edits. Each contract
// goes to a path derived from its domain and id, so several contracts coexist
// and a repeat run updates the same file.
func synthesizeDataAccess(prop *Proposal, req Request, authoritative []Evidence) string {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	pol := dataaccess.Policy{Now: now}
	if req.DataAccess != nil {
		pol = req.DataAccess.Policy
		pol.Now = now
	}
	cands, reason := findDescriptors(authoritative)
	if len(cands) == 0 {
		if reason == "" {
			reason = "no-descriptor"
		}
		return reason
	}
	haystack := strings.ToLower(strings.Join(append([]string{req.Summary, req.Observed, req.Expected}, req.Feedback...), " "))
	var matched []descriptorCandidate
	for _, c := range cands {
		if c.matches(haystack) {
			matched = append(matched, c)
		}
	}
	if len(matched) == 0 {
		return "no-matching-descriptor"
	}
	byID := map[string]descriptorCandidate{}
	var order []string
	for _, c := range matched {
		id, _ := c.raw["id"].(string)
		if prior, dup := byID[id]; dup {
			if prior.block != c.block {
				return "conflicting-descriptors"
			}
			continue
		}
		byID[id] = c
		order = append(order, id)
	}
	sort.Strings(order)
	lim := DefaultLimits()
	if len(order) > lim.MaxClaims {
		return "too-many-descriptors"
	}
	var edits []Edit
	var claims []Claim
	var targets []string
	for i, id := range order {
		cand := byID[id]
		claimID := fmt.Sprintf("c%d", i+1)
		built, reason := cand.build(req.Files, pol, now)
		if reason != "" {
			return reason
		}
		if built.unchanged {
			continue
		}
		span := EvidenceSpan{SnapshotID: cand.ev.ID, EvidenceID: cand.ev.ID, Digest: cand.ev.Digest, StartByte: cand.start, EndByte: cand.end,
			QuoteSHA256: Sha256Hex([]byte(cand.ev.Content[cand.start:cand.end]))}
		claims = append(claims, Claim{
			ID: claimID, Claim: "The pinned descriptor declares data-access contract " + id + ".", EvidenceIDs: []string{cand.ev.ID},
			Subject: "data-access/" + id, Predicate: PredicateDeclaredBy, Value: id, Scope: "workspace",
			Spans: []EvidenceSpan{fillLines(span, cand.ev.Content)},
		})
		edit := built.edit
		if req.Paths.CheckPath(edit.Path) != nil {
			return "path-denied"
		}
		edit.ClaimIDs = []string{claimID}
		edits = append(edits, edit)
		targets = append(targets, edit.Path)
	}
	if len(edits) == 0 {
		return "already-correct"
	}
	prop.Edits = append(prop.Edits, edits...)
	prop.Claims = append(prop.Claims, claims...)
	prop.TargetPaths = append(prop.TargetPaths, targets...)
	prop.Decision = DecisionUpdate
	return ""
}

type descriptorCandidate struct {
	ev         Evidence
	block      string
	start, end int
	raw        map[string]any
}

// serverAssigned are the descriptor keys the server decides. A descriptor may
// not set its own authority, so these are ignored when present.
var serverAssigned = []string{"schema_version", "scope", "classification", "sources", "last_reviewed", "review_due", "examples"}

var descriptorTitle = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._()/-]{0,119}$`)

// findDescriptors scans authoritative evidence for data_access mappings. It
// reads bytes as text and never executes anything.
func findDescriptors(evidence []Evidence) ([]descriptorCandidate, string) {
	var out []descriptorCandidate
	reason := ""
	for _, ev := range evidence {
		if !Authoritative(ev) {
			continue
		}
		lines := strings.SplitAfter(ev.Content, "\n")
		pos := make([]int, len(lines)+1)
		for i, l := range lines {
			pos[i+1] = pos[i] + len(l)
		}
		for i := 0; i < len(lines); i++ {
			if strings.TrimRight(lines[i], " \t\r\n") != dataaccess.FrontmatterKey+":" {
				continue
			}
			start, end, j := pos[i], pos[i+1], i+1
			for ; j < len(lines); j++ {
				t := strings.TrimRight(lines[j], "\r\n")
				if t != "" && t[0] != ' ' && t[0] != '\t' {
					break
				}
				if strings.TrimSpace(t) != "" {
					end = pos[j+1]
				}
			}
			i = j - 1
			block := ev.Content[start:end]
			if len(block) > DefaultLimits().MaxQuoteBytes {
				reason = "descriptor-too-large"
				continue
			}
			var doc map[string]any
			if err := yaml.Unmarshal([]byte(block), &doc); err != nil {
				reason = "descriptor-invalid"
				continue
			}
			raw, ok := doc[dataaccess.FrontmatterKey].(map[string]any)
			if !ok {
				reason = "descriptor-invalid"
				continue
			}
			if id, _ := raw["id"].(string); id == "" {
				reason = "descriptor-incomplete"
				continue
			}
			out = append(out, descriptorCandidate{ev: ev, block: block, start: start, end: end, raw: raw})
		}
	}
	return out, reason
}

// matches reports whether the gap text names this contract: its id, its
// resource, its contract or its operation. A domain alone is too broad.
func (c descriptorCandidate) matches(haystack string) bool {
	consider := func(v string) bool { return len(v) >= 6 && strings.Contains(haystack, strings.ToLower(v)) }
	if id, _ := c.raw["id"].(string); consider(id) {
		return true
	}
	if ref, ok := c.raw["source_ref"].(map[string]any); ok {
		if r, _ := ref["resource_id"].(string); consider(r) {
			return true
		}
	}
	if v, ok := c.raw["validation"].(map[string]any); ok {
		if r, _ := v["contract_ref"].(string); consider(r) {
			return true
		}
	}
	if a, ok := c.raw["access"].(map[string]any); ok {
		if r, _ := a["operation"].(string); consider(r) {
			return true
		}
	}
	return false
}

type builtContract struct {
	edit      Edit
	unchanged bool
}

// build validates the descriptor as a contract and renders the file edit. The
// second result is a stable abstain reason.
func (c descriptorCandidate) build(files map[string]string, pol dataaccess.Policy, now time.Time) (builtContract, string) {
	if c.ev.SourceID == "" {
		return builtContract{}, "source-unregistered"
	}
	resource, ok := pinnedResource(c.ev)
	if !ok {
		return builtContract{}, "source-unpinned"
	}
	raw := map[string]any{}
	for k, v := range c.raw {
		raw[k] = v
	}
	for _, k := range serverAssigned {
		delete(raw, k)
	}
	title, _ := raw["title"].(string)
	delete(raw, "title")
	delete(raw, "description")
	if ref, ok := raw["source_ref"].(map[string]any); !ok || ref["connection_id"] != c.ev.SourceID {
		// The contract must name the registered source the descriptor came
		// from, not another one.
		return builtContract{}, "source-mismatch"
	}
	today := now.Format("2006-01-02")
	srcID := sourceEntryID(c.ev)
	raw["schema_version"] = dataaccess.SchemaVersion
	raw["scope"] = dataaccess.ScopeWorkspace
	raw["classification"] = dataaccess.ClassShareable
	raw["sources"] = []any{srcID}
	raw["last_reviewed"] = today
	raw["review_due"] = now.AddDate(0, 0, dataAccessReviewDays).Format("2006-01-02")
	contract, findings := dataaccess.Parse(raw)
	if len(findings) == 0 {
		contract.Provenance = []dataaccess.SourceEntry{{ID: srcID, Resource: resource}}
		findings = dataaccess.Validator{}.Validate(contract, nil, pol)
	}
	if errs := dataaccess.Errors(findings); len(errs) > 0 {
		switch errs[0].Code {
		case "missing-field", "missing-operation", "missing-schema-check":
			return builtContract{}, "descriptor-incomplete"
		}
		return builtContract{}, "descriptor-invalid"
	}
	if title == "" || !descriptorTitle.MatchString(title) {
		title = "Read " + contract.SourceRef.ResourceID + " (" + contract.Provider + ")"
	}
	pageSource := dataaccess.PageSource{ID: srcID, Resource: resource, Title: path.Base(strings.TrimPrefix(c.ev.Location, "github://"))}
	return renderContractEdit(files, contract, title, pageSource, now)
}

// renderContractEdit creates the page, or updates the existing page that
// declares the same contract id, wherever it lives. An update replaces only the
// sources and data_access blocks. Everything else in the file is kept.
func renderContractEdit(files map[string]string, contract dataaccess.Contract, title string, src dataaccess.PageSource, now time.Time) (builtContract, string) {
	if existingPath, text, ok := findContract(files, contract.ID); ok {
		concept, _, _ := okf.ParseConcept(existingPath, []byte(text), now)
		old, _, _ := dataaccess.FromConcept(concept)
		sources := mergeSources(concept, src)
		contract.Sources = []string{src.ID}
		for _, s := range sources {
			if s.Resource == src.Resource {
				contract.Sources = []string{s.ID}
			}
		}
		if dataaccess.SameAccess(old, contract) && citesResource(concept, src.Resource) {
			return builtContract{unchanged: true}, ""
		}
		srcBlock, err := dataaccess.SourcesBlock(sources)
		if err != nil {
			return builtContract{}, "render-failed"
		}
		block, err := dataaccess.ContractBlock(contract)
		if err != nil {
			return builtContract{}, "render-failed"
		}
		next, ok := dataaccess.ReplaceBlock(text, "sources", srcBlock, dataaccess.FrontmatterKey)
		if ok {
			next, ok = dataaccess.ReplaceBlock(next, dataaccess.FrontmatterKey, block, "")
		}
		if !ok {
			return builtContract{}, "existing-layout"
		}
		return builtContract{edit: Edit{Path: existingPath, Old: text, New: next}}, ""
	}
	target := dataaccess.PagePath(contract)
	if _, taken := files[target]; taken {
		return builtContract{}, "path-collision"
	}
	page, err := dataaccess.Render(dataaccess.Page{
		Title: title,
		// One sentence: a frontmatter line that splits into several would
		// read as unquoted prose.
		Description: "Structured data-access contract for " + contract.SourceRef.ResourceID + " that describes how to read current data and stores no rows and grants no access",
		Status:      "stable", GeneratedBy: "curator:data-access", GeneratedAt: now.Format(time.RFC3339),
		Sources: []dataaccess.PageSource{src}, Contract: contract,
	})
	if err != nil {
		return builtContract{}, "render-failed"
	}
	return builtContract{edit: Edit{Path: target, New: page}}, ""
}

// findContract locates the page that declares id, wherever it lives.
func findContract(files map[string]string, id string) (string, string, bool) {
	paths := make([]string, 0, len(files))
	for p, text := range files {
		if strings.HasSuffix(p, ".md") && strings.Contains(text, dataaccess.FrontmatterKey+":") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	for _, p := range paths {
		concept, _, ok := okf.ParseConcept(p, []byte(files[p]), time.Time{})
		if !ok || !dataaccess.IsDataAccess(concept) {
			continue
		}
		if c, has, _ := dataaccess.FromConcept(concept); has && c.ID == id {
			return p, files[p], true
		}
	}
	return "", "", false
}

func citesResource(c okf.Concept, resource string) bool {
	for _, s := range c.Sources {
		if !s.Ignored && s.Resource == resource {
			return true
		}
	}
	return false
}

// mergeSources keeps the page's existing sources (id, resource and title) and
// upserts the one that backs the contract. An older pin of the same file is
// replaced in place so the id stays stable.
func mergeSources(c okf.Concept, src dataaccess.PageSource) []dataaccess.PageSource {
	var out []dataaccess.PageSource
	placed := false
	for _, s := range c.Sources {
		if s.Ignored || s.ID == "" || s.Resource == "" {
			continue
		}
		entry := dataaccess.PageSource{ID: s.ID, Resource: s.Resource, Title: s.Title}
		switch {
		case s.Resource == src.Resource:
			placed = true
		case sameFile(s.Resource, src.Resource):
			entry.Resource, placed = src.Resource, true
		}
		out = append(out, entry)
	}
	if !placed {
		out = append(out, src)
	}
	return out
}

var blobRE = regexp.MustCompile(`^(https://github\.com/[^/]+/[^/]+/blob/)[0-9a-f]{40}(/.+)$`)

func sameFile(a, b string) bool {
	x, y := blobRE.FindStringSubmatch(a), blobRE.FindStringSubmatch(b)
	return x != nil && y != nil && x[1] == y[1] && x[2] == y[2]
}

var githubLoc = regexp.MustCompile(`^github://([^/]+)/([^/]+)/(.+)$`)

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// pinnedResource is the OKF source resource for a piece of evidence: the
// GitHub blob URL at the exact commit it was read at. The publication gate
// resolves it back to the registered source.
func pinnedResource(ev Evidence) (string, bool) {
	m := githubLoc.FindStringSubmatch(ev.Location)
	if m == nil || !shaRE.MatchString(ev.Revision) {
		return "", false
	}
	return "https://github.com/" + m[1] + "/" + m[2] + "/blob/" + ev.Revision + "/" + m[3], true
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

// sourceEntryID is a stable id for the OKF sources entry of one piece of
// evidence: the file's base name plus a short hash of its location.
func sourceEntryID(ev Evidence) string {
	base := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(path.Base(ev.Location)), "-"), "-")
	if len(base) > 40 {
		base = base[:40]
	}
	if base == "" {
		base = "source"
	}
	return base + "-" + Sha256Hex([]byte(ev.Location))[:6]
}
