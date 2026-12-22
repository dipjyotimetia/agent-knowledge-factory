package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// Reasons a merged file is left out of a release.
const (
	// WithheldClaims means no current contract or policy source supports the
	// changed text.
	WithheldClaims = "claim-evidence"
	// WithheldAccess means the changed text cites a source version that is
	// not stored, not registered or not shareable.
	WithheldAccess = "source-access"
	// WithheldProposal means the change came from a merged curator pull
	// request whose recorded evidence no longer validates.
	WithheldProposal = "unvalidated-proposal"
)

// Withheld is one merged file a release does not serve, because the change
// has no valid evidence. The release serves the last approved text of the
// file instead, or nothing when the file is new. That text is always a Git
// blob: ServedSHA names the commit that holds it, so Git stays the source of
// truth for everything served. It holds no content.
type Withheld struct {
	Path string `json:"path"`
	// Digest is the SHA-256 of the text left out. It is empty when the
	// change removed the file.
	Digest string `json:"digest,omitempty"`
	// ServedSHA is empty when no approved text exists.
	ServedSHA string `json:"served_sha,omitempty"`
	// ProposalID is the merged curator proposal that changed the file, if any.
	ProposalID string `json:"proposal_id,omitempty"`
	Reason     string `json:"reason"`
}

// withheldOf reads what a release left out. The active release is bound to
// the receipt that installed it last, which a rollback replaces.
func (s *Service) withheldOf(ctx context.Context, releaseID string) ([]Withheld, error) {
	if releaseID == "" {
		return nil, nil
	}
	var out []Withheld
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = withheldTx(ctx, tx, s.Workspace, releaseID)
		return err
	})
	return out, wrapOp("read withheld files", err)
}

func withheldTx(ctx context.Context, tx pgx.Tx, workspace, releaseID string) ([]Withheld, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT r.withheld FROM knowledge_releases l JOIN workspaces w ON w.id=l.workspace_id
        JOIN publication_receipts r ON r.workspace_id=l.workspace_id AND r.candidate_id=
            CASE WHEN w.active_release_id=l.id THEN coalesce(w.active_publication_receipt_id,l.receipt_id) ELSE l.receipt_id END
        WHERE l.workspace_id=$1 AND l.id=$2::uuid`, workspace, releaseID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Withheld
	return out, json.Unmarshal(raw, &out)
}

// overlay is the tree a release serves: the Git tree with every withheld file
// put back to its last approved text.
func (s *Service) overlay(ctx context.Context, files map[string]string, withheld []Withheld) (map[string]string, error) {
	if len(withheld) == 0 {
		return files, nil
	}
	out := maps.Clone(files)
	for _, w := range withheld {
		if w.ServedSHA == "" {
			delete(out, w.Path)
			continue
		}
		approved, err := s.Forge.Tree(ctx, w.ServedSHA)
		if err != nil {
			return nil, err
		}
		body, ok := approved[w.Path]
		if !ok {
			return nil, fmt.Errorf("%w: approved text of %s is not in %s", ErrRejected, w.Path, w.ServedSHA)
		}
		out[w.Path] = body
	}
	return out, nil
}

// servedTree is the tree the baseline release serves and what it left out.
func (s *Service) servedTree(ctx context.Context, base Baseline) (map[string]string, []Withheld, error) {
	withheld, err := s.withheldOf(ctx, base.ReleaseID)
	if err != nil {
		return nil, nil, err
	}
	files, err := s.Forge.Tree(ctx, base.SHA)
	if err != nil {
		return nil, nil, err
	}
	served, err := s.overlay(ctx, files, withheld)
	return served, withheld, err
}

// carryWithheld applies the baseline's withheld files to a proposed tree. A
// proposal starts from Git, so the text left out of the release is still in
// it, and the release this proposal leads to will leave it out again. ok is
// false when the proposal changes a withheld file: such a change builds on
// text nobody could validate, and cannot be evaluated until that is resolved.
// prBase is the commit a pull request started from, if any: one opened before
// the withheld text was merged still holds the older text, unchanged.
func (s *Service) carryWithheld(ctx context.Context, files map[string]string, prBase string, withheld []Withheld) (served map[string]string, ok bool, err error) {
	var origin map[string]string
	for _, w := range withheld {
		body, exists := files[w.Path]
		if exists == (w.Digest != "") && (!exists || Digest([]byte(body)) == w.Digest) {
			continue
		}
		if prBase == "" {
			return nil, false, nil
		}
		if origin == nil {
			if origin, err = s.Forge.Tree(ctx, prBase); err != nil {
				return nil, false, err
			}
		}
		if was, had := origin[w.Path]; had != exists || was != body {
			return nil, false, nil
		}
	}
	served, err = s.overlay(ctx, files, withheld)
	return served, true, err
}

// citedIn returns the resources one file of a tree cites, in the form the
// gate checks them.
func citedIn(name, body string) []string {
	if path.Base(name) == "SKILL.md" {
		return skills.CitedIn(body)
	}
	if !strings.HasSuffix(name, ".md") {
		return nil
	}
	concept, _, ok := okf.ParseConcept(name, []byte(body), time.Time{})
	if !ok {
		return nil
	}
	var out []string
	for _, source := range concept.Sources {
		out = append(out, source.Resource)
	}
	return out
}

// citable is what a set of evidence lets a page cite, and which of those
// citations carry authority.
type citable struct{ allowed, authoritative map[string]bool }

func citableFrom(evidence EvidenceSet) citable {
	out := citable{allowed: map[string]bool{}, authoritative: map[string]bool{}}
	for _, source := range evidence {
		if source.Location == "" || source.Revision == "" || source.Digest == "" || policy.Redact(source.Content) != source.Content {
			continue
		}
		approved := curator.Authoritative(source)
		note := func(resource string) {
			out.allowed[resource] = true
			out.authoritative[resource] = approved
		}
		note(source.Location)
		if url := versionURL(source); url != "" {
			note(url)
		}
	}
	return out
}

// versionURL is the resource that cites exactly this version. Only GitHub has
// one: a blob URL at a commit.
func versionURL(ev curator.Evidence) string {
	repoPath, ok := strings.CutPrefix(ev.Location, "github://")
	parts := strings.SplitN(repoPath, "/", 3)
	if !ok || len(parts) != 3 || !shaPattern.MatchString(ev.Revision) {
		return ""
	}
	return "https://github.com/" + parts[0] + "/" + parts[1] + "/blob/" + ev.Revision + "/" + parts[2]
}

// supporting is the evidence that may support new text citing these
// resources: every current version, and an older one only when the text cites
// exactly that version. A person who writes against a superseded policy has
// to say so.
func supporting(evidence EvidenceSet, cited []string) EvidenceSet {
	var out EvidenceSet
	for _, ev := range evidence {
		if !curator.Authoritative(ev) || ev.Revision == "" || ev.Digest == "" || ev.Content == "" || policy.Redact(ev.Content) != ev.Content {
			continue
		}
		if ev.Superseded {
			if url := versionURL(ev); url == "" || !slices.Contains(cited, url) {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

// mergePlan is what a release of one head serves.
type mergePlan struct {
	served   map[string]string
	withheld []Withheld
	evidence EvidenceSet
}

// planRelease decides which merged changes a release may serve. Each file
// that differs from what the baseline serves must be a validated curator
// change or be supported by a current contract or policy source, and may cite
// only stored, shareable source versions. A file that fails is withheld
// instead of blocking everything merged beside it. A curator pull request and
// a skill directory are served whole or not at all, because their files were
// reviewed together. The result still has to pass every other release gate.
func (s *Service) planRelease(ctx context.Context, base Baseline, head string, files map[string]string) (mergePlan, error) {
	before, carried, err := s.servedTree(ctx, base)
	if err != nil {
		return mergePlan{}, err
	}
	merged, err := s.mergedProposals(ctx, base, head, files)
	if err != nil {
		return mergePlan{}, err
	}
	cited := map[string][]string{}
	resources := []string{}
	for name, body := range files {
		cited[name] = citedIn(name, body)
		resources = append(resources, cited[name]...)
	}
	for name, body := range before {
		if files[name] != body {
			resources = append(resources, citedIn(name, body)...)
		}
	}
	evidence, err := s.Sources(ctx, newEvidenceQuery(resources, nil))
	if err != nil {
		return mergePlan{}, err
	}
	changed := map[string]bool{}
	for name, body := range files {
		if old, ok := before[name]; !ok || old != body {
			changed[name] = true
		}
	}
	for name := range before {
		if _, ok := files[name]; !ok {
			changed[name] = true
		}
	}
	reasons, owner := map[string]string{}, map[string]string{}
	var groups [][]string
	// Apply validated patches to the previous tree. Metadata and other claims
	// that remain in a direct push still have to be grounded.
	expected := maps.Clone(before)
	for _, m := range merged {
		var group []string
		for _, edit := range m.item.proposal.Edits {
			group = append(group, edit.Path)
			if changed[edit.Path] {
				owner[edit.Path] = m.item.id
				if !m.grounded {
					reasons[edit.Path] = WithheldProposal
				}
			}
		}
		if m.grounded {
			applyEdits(expected, m.item.proposal.Edits)
		}
		groups = append(groups, group)
	}
	groups = append(groups, skillGroups(files, before)...)
	knownText := make(map[string]bool, len(before))
	for _, body := range before {
		knownText[body] = true
	}
	allowed := citableFrom(evidence).allowed
	for name := range changed {
		body, exists := files[name]
		if !exists || reasons[name] != "" || name == "index.md" || name == "log.md" {
			continue
		}
		// An import draft is not served: it is grounded when a reviewed
		// change promotes it to stable, which this check then sees.
		concept, _, ok := okf.ParseConcept(name, []byte(body), time.Time{})
		draft := ok && importDraft(concept)
		if body != expected[name] && !knownText[body] && !draft &&
			!groundedChange(expected, curator.Edit{Path: name, Old: expected[name], New: body}, supporting(evidence, cited[name])) {
			reasons[name] = WithheldClaims
			continue
		}
		for _, resource := range cited[name] {
			if !allowed[resource] {
				reasons[name] = WithheldAccess
			}
		}
	}
	spreadReasons(groups, changed, reasons)

	servedAt := map[string]string{}
	for _, w := range carried {
		servedAt[w.Path] = w.ServedSHA
	}
	plan := mergePlan{served: files, evidence: evidence}
	if len(reasons) == 0 {
		return plan, nil
	}
	plan.served = maps.Clone(files)
	for _, name := range slices.Sorted(maps.Keys(reasons)) {
		w := Withheld{Path: name, ProposalID: owner[name], Reason: reasons[name]}
		if body, ok := files[name]; ok {
			w.Digest = Digest([]byte(body))
		}
		if body, ok := before[name]; ok {
			w.ServedSHA = base.SHA
			if at := servedAt[name]; at != "" {
				w.ServedSHA = at
			}
			plan.served[name] = body
		} else {
			delete(plan.served, name)
		}
		plan.withheld = append(plan.withheld, w)
	}
	return plan, nil
}

// unprovenWithoutBaseline reports whether a head that is about to become the
// first active release carries a change that a release would withhold: a
// merged curator pull request that no longer validates, or text an earlier
// release left out. The second matters after a quarantine that left nothing
// safe to serve: the pointer is cleared, and with it the record of what the
// last release left out.
func (s *Service) unprovenWithoutBaseline(ctx context.Context, head string, files map[string]string) (bool, error) {
	merged, err := s.mergedProposals(ctx, Baseline{}, head, files)
	if err != nil {
		return false, err
	}
	earlier, err := s.everWithheld(ctx)
	if err != nil {
		return false, err
	}
	for _, m := range merged {
		if !m.grounded {
			return true, nil
		}
	}
	for _, w := range earlier {
		body, exists := files[w.Path]
		if !exists || Digest([]byte(body)) != w.Digest {
			continue
		}
		expected := map[string]string{}
		if w.ServedSHA != "" {
			approved, err := s.Forge.Tree(ctx, w.ServedSHA)
			if err != nil {
				return false, err
			}
			expected = maps.Clone(approved)
		}
		for _, m := range merged {
			applyEdits(expected, m.item.proposal.Edits)
		}
		if expected[w.Path] == body {
			continue
		}
		cited := citedIn(w.Path, body)
		evidence, err := s.Sources(ctx, newEvidenceQuery(cited, nil))
		if err != nil {
			return false, err
		}
		if !groundedChange(expected, curator.Edit{Path: w.Path, Old: expected[w.Path], New: body}, supporting(evidence, cited)) {
			return true, nil
		}
	}
	return false, nil
}

// applyEdits applies a validated proposal to a tree, in place.
func applyEdits(tree map[string]string, edits []curator.Edit) {
	for _, edit := range edits {
		if edit.Old != "" {
			tree[edit.Path] = strings.Replace(tree[edit.Path], edit.Old, edit.New, 1)
		} else if _, exists := tree[edit.Path]; !exists {
			tree[edit.Path] = edit.New
		}
	}
}

// everWithheld lists the texts that a validated candidate left out, except
// those of a proposal that a later release served after all.
func (s *Service) everWithheld(ctx context.Context) ([]Withheld, error) {
	var out []Withheld
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT w->>'path', w->>'digest', coalesce(w->>'served_sha','')
			FROM publication_receipts r, jsonb_array_elements(r.withheld) w
			WHERE r.workspace_id=$1 AND w->>'digest' IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM proposal_merge_links l
					WHERE l.workspace_id=r.workspace_id AND l.proposal_id::text=w->>'proposal_id') ORDER BY 1,2,3`, s.Workspace)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Withheld, error) {
			var w Withheld
			return w, row.Scan(&w.Path, &w.Digest, &w.ServedSHA)
		})
		return err
	})
	return out, wrapOp("read withheld files", err)
}

// skillGroups lists the files of every skill directory of either tree.
func skillGroups(trees ...map[string]string) [][]string {
	dirs := map[string]map[string]bool{}
	for _, tree := range trees {
		for name := range tree {
			if path.Base(name) == "SKILL.md" && path.Dir(name) != "." {
				dirs[path.Dir(name)] = map[string]bool{}
			}
		}
	}
	for _, tree := range trees {
		for name := range tree {
			for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
				if files, ok := dirs[dir]; ok {
					files[name] = true
				}
			}
		}
	}
	out := make([][]string, 0, len(dirs))
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		out = append(out, slices.Sorted(maps.Keys(dirs[dir])))
	}
	return out
}

// spreadReasons withholds every changed file of a group that has one withheld
// file, until nothing changes: a pull request may touch two skills.
func spreadReasons(groups [][]string, changed map[string]bool, reasons map[string]string) {
	for again := true; again; {
		again = false
		for _, group := range groups {
			reason := ""
			for _, name := range group {
				if reason = reasons[name]; reason != "" {
					break
				}
			}
			if reason == "" {
				continue
			}
			for _, name := range group {
				if changed[name] && reasons[name] == "" {
					reasons[name], again = reason, true
				}
			}
		}
	}
}

// touchesWithheld reports whether a proposal edits a withheld file.
func touchesWithheld(edits []curator.Edit, withheld []Withheld) bool {
	return slices.ContainsFunc(edits, func(e curator.Edit) bool {
		return slices.ContainsFunc(withheld, func(w Withheld) bool { return w.Path == e.Path })
	})
}

// maxWithheldAudit bounds the files one audit event names.
const maxWithheldAudit = 50

// auditWithheldTx records the files a release leaves out that the release it
// replaces did not, so each one alerts once.
func auditWithheldTx(ctx context.Context, tx pgx.Tx, workspace, sha string, before, after []Withheld) error {
	type key struct{ path, digest string }
	had := map[key]bool{}
	for _, w := range before {
		had[key{w.Path, w.Digest}] = true
	}
	added := make([]Withheld, 0, len(after))
	for _, w := range after {
		if !had[key{w.Path, w.Digest}] {
			added = append(added, w)
		}
	}
	if len(added) == 0 {
		return nil
	}
	_, err := audit.Append(ctx, tx, workspace, audit.Event{Actor: "publication", Action: "publication-withheld", ObjectType: "workspace",
		ObjectID: workspace, Revision: sha, Details: map[string]any{"new": len(added), "total": len(after), "files": added[:min(len(added), maxWithheldAudit)]}})
	return err
}
