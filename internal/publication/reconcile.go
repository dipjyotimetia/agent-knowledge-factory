package publication

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type mapping struct {
	id, branch, base string
	number           int
	proposal         curator.Proposal
}

// RecordMapping binds proposal id to the pull request the forge opened for it.
// An existing mapping must match exactly, otherwise it returns ErrIdentity.
func (s *Service) RecordMapping(ctx context.Context, id, base string, result publish.Result) error {
	if result.Number < 1 || result.Branch == "" || result.HeadSHA == "" || base == "" {
		return ErrIdentity
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE proposals SET forge_repository=$3,forge_installation=$4,forge_base_branch=$5,
            forge_base_sha=$6,git_pr_number=$7,git_branch=$8,head_sha=$9,git_pr_url=$10,approval_status='open'
            WHERE workspace_id=$1 AND id=$2 AND (forge_repository IS NULL OR
            (forge_repository=$3 AND forge_installation=$4 AND forge_base_branch=$5 AND forge_base_sha=$6 AND git_pr_number=$7 AND git_branch=$8))`,
			s.Workspace, id, s.Identity.Repository, s.Identity.Installation, s.Identity.Branch, base, result.Number, result.Branch, result.HeadSHA, result.URL)
		if err == nil && tag.RowsAffected() != 1 {
			return ErrIdentity
		}
		return err
	})
	return wrapOp("record PR mapping", err)
}

func (s *Service) getMapping(ctx context.Context, id string) (mapping, error) {
	var item mapping
	var edits, claims, sources []byte
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id::text,git_branch,coalesce(forge_base_sha,''),coalesce(git_pr_number,0),
            decision,edits,claim_evidence_map,source_revisions FROM proposals WHERE workspace_id=$1 AND id=$2`,
			s.Workspace, id).Scan(&item.id, &item.branch, &item.base, &item.number, &item.proposal.Decision, &edits, &claims, &sources)
	})
	if err != nil {
		return item, err
	}
	for _, pair := range []struct {
		raw         []byte
		destination any
	}{{edits, &item.proposal.Edits}, {claims, &item.proposal.Claims}, {sources, &item.proposal.SourceRevisions}} {
		if err := json.Unmarshal(pair.raw, pair.destination); err != nil {
			return item, err
		}
	}
	return item, nil
}

func (s *Service) exactPR(ctx context.Context, item mapping) (publish.PullRequest, error) {
	pr, err := s.Forge.PullRequest(ctx, item.number)
	if err != nil {
		return pr, err
	}
	if pr.Number != item.number || pr.Branch != item.branch || item.base == "" {
		return pr, ErrIdentity
	}
	return pr, nil
}

func grounded(item mapping, original, actual map[string]string, evidence EvidenceSet) bool {
	pinned := make(EvidenceSet, 0, len(evidence))
	for _, ev := range evidence {
		for _, source := range item.proposal.SourceRevisions {
			if ev.Location == source.Location && ev.Revision == source.Revision && ev.Digest == source.Digest &&
				ev.Revision != "" && ev.Digest != "" {
				pinned = append(pinned, ev)
				break
			}
		}
	}
	if len(item.proposal.Edits) == 0 || len(pinned) == 0 ||
		curator.Validate(curator.Request{Files: original, Evidence: pinned}, item.proposal) != nil {
		return false
	}
	expected := maps.Clone(original)
	for _, edit := range item.proposal.Edits {
		if edit.Old == "" {
			expected[edit.Path] = edit.New
		} else {
			expected[edit.Path] = strings.Replace(expected[edit.Path], edit.Old, edit.New, 1)
		}
	}
	return maps.Equal(expected, actual)
}

// openMappings is the filter of the proposals a merge may still complete.
const openMappings = `approval_status IN ('open','approved','changes-requested')
            AND NOT EXISTS (SELECT 1 FROM proposal_merge_links l WHERE l.workspace_id=p.workspace_id AND l.proposal_id=p.id)`

// mappings lists mapped proposals by filter, which may use $5 for a release.
func (s *Service) mappings(ctx context.Context, filter, release string) ([]string, error) {
	var ids []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM proposals p WHERE p.workspace_id=$1 AND forge_repository=$2
            AND forge_installation=$3 AND forge_base_branch=$4 AND git_pr_number>0 AND $5::text IS NOT NULL AND (`+filter+`)
            ORDER BY created_at,id`, s.Workspace, s.Identity.Repository, s.Identity.Installation, s.Identity.Branch, release)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return ids, err
}

func (s *Service) pendingMappings(ctx context.Context) ([]string, error) {
	return s.mappings(ctx, openMappings, "")
}

// mergeMatch is a curator pull request whose merged change is in a head.
type mergeMatch struct {
	item mapping
	pr   publish.PullRequest
	// grounded is false when the change does not validate against the
	// evidence the proposal recorded.
	grounded bool
}

// mergedProposals lists the curator pull requests that explain a difference
// between the baseline and a head: those a merge has not completed yet, and
// those that a release newer than the baseline already completed, which
// matter when the baseline is a rollback.
func (s *Service) mergedProposals(ctx context.Context, base Baseline, head string, files map[string]string) ([]mergeMatch, error) {
	ids, err := s.mappings(ctx, openMappings+` OR EXISTS (SELECT 1 FROM proposal_merge_links l
            JOIN knowledge_releases r ON (r.workspace_id,r.id)=(l.workspace_id,l.release_id)
            JOIN knowledge_releases b ON b.workspace_id=l.workspace_id AND b.id::text=$5
            WHERE l.workspace_id=p.workspace_id AND l.proposal_id=p.id AND r.installed_at>b.installed_at)`, base.ReleaseID)
	if err != nil {
		return nil, err
	}
	return s.matches(ctx, ids, head, files)
}

func (s *Service) matches(ctx context.Context, ids []string, head string, files map[string]string) ([]mergeMatch, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if s.Sources == nil {
		return nil, ErrRejected
	}
	var matches []mergeMatch
	var versions []curator.Source
	for _, id := range ids {
		item, err := s.getMapping(ctx, id)
		if err != nil {
			return nil, err
		}
		// The proposed patch has to be in the head tree. One that is not was
		// not merged, or a person has replaced it since and it is an ordinary
		// change. Checked first, because it needs no forge request: most
		// proposals here are pull requests that nobody merged yet.
		if !survivingEdits(item.proposal.Edits, files) {
			continue
		}
		pr, err := s.exactPR(ctx, item)
		if errors.Is(err, publish.ErrPRMismatch) || errors.Is(err, ErrIdentity) {
			if err := s.recordMappingMismatch(ctx, item.id); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if pr.MergeSHA == "" {
			continue
		}
		contained, err := s.Forge.IsAncestor(ctx, pr.MergeSHA, head)
		if err != nil {
			return nil, err
		}
		if !contained {
			continue
		}
		merged, err := s.Forge.Tree(ctx, pr.MergeSHA)
		if err != nil {
			return nil, err
		}
		// It has to be in the merge the forge reports as well.
		if !survivingEdits(item.proposal.Edits, merged) {
			continue
		}
		matches = append(matches, mergeMatch{item: item, pr: pr})
		versions = append(versions, item.proposal.SourceRevisions...)
	}
	if len(matches) == 0 {
		return nil, nil
	}
	evidence, err := s.Sources(ctx, newEvidenceQuery(nil, versions))
	if err != nil {
		return nil, err
	}
	for i, m := range matches {
		original, err := s.Forge.Tree(ctx, m.item.base)
		if err != nil {
			return nil, err
		}
		reviewed, err := s.Forge.Tree(ctx, m.pr.HeadSHA)
		if err != nil {
			return nil, err
		}
		matches[i].grounded = grounded(m.item, original, reviewed, evidence)
	}
	return matches, nil
}

func survivingEdits(edits []curator.Edit, files map[string]string) bool {
	if len(edits) == 0 {
		return false
	}
	for _, edit := range edits {
		body, exists := files[edit.Path]
		if !exists || edit.New == "" || strings.Count(body, edit.New) != 1 {
			return false
		}
		if edit.Old != "" && !strings.Contains(edit.New, edit.Old) && strings.Contains(body, edit.Old) {
			return false
		}
	}
	return true
}

// groundedChange reports whether one source of evidence supports the whole
// change. evidence is what supporting returned for it.
func groundedChange(base map[string]string, edit curator.Edit, evidence EvidenceSet) bool {
	if edit.Old == "" {
		return false
	}
	for _, ev := range evidence {
		claims := []curator.Claim{{Claim: "Knowledge update", EvidenceIDs: []string{ev.ID}}}
		if _, err := curator.Manual(curator.Request{Files: base, Evidence: []curator.Evidence{ev}}, []curator.Edit{edit}, claims); err == nil {
			return true
		}
	}
	return false
}

// reconcile completes the proposals whose merged change the release serves. A
// proposal with a withheld file stays open: its gap is not fixed until a
// release serves the fix.
func (s *Service) reconcile(ctx context.Context, release string, generation int64, head string, files map[string]string, withheld []Withheld) error {
	ids, err := s.pendingMappings(ctx)
	if err != nil {
		return err
	}
	matches, err := s.matches(ctx, ids, head, files)
	if err != nil {
		return err
	}
	matches = slices.DeleteFunc(matches, func(m mergeMatch) bool {
		return !m.grounded || touchesWithheld(m.item.proposal.Edits, withheld)
	})
	recheck, err := s.unverifiedMergedGaps(ctx, head)
	if err != nil || (len(matches) == 0 && len(recheck) == 0) {
		return err
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var active string
		var currentGeneration int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''), publication_generation FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).Scan(&active, &currentGeneration); err != nil {
			return err
		}
		if active != release || currentGeneration != generation {
			return ErrStale
		}
		var raw []byte
		var scoredAt time.Time
		if err := tx.QueryRow(ctx, `SELECT r.results,r.created_at FROM knowledge_releases l JOIN workspaces w ON w.id=l.workspace_id JOIN publication_receipts r
            ON (r.workspace_id,r.candidate_id)=(l.workspace_id,coalesce(w.active_publication_receipt_id,l.receipt_id)) WHERE l.workspace_id=$1 AND l.id=$2`, s.Workspace, release).Scan(&raw, &scoredAt); err != nil {
			return err
		}
		var reports [2]evaluations.Report
		if err := json.Unmarshal(raw, &reports); err != nil {
			return err
		}
		for _, match := range matches {
			if err := s.reconcileMatch(ctx, tx, release, head, match, reports, scoredAt); err != nil {
				return err
			}
		}
		// A gap whose merged fix did not prove itself at its own promotion is
		// checked again against every later release that still serves the
		// fix, so a release that does fix it closes the loop.
		for _, id := range recheck {
			if err := s.advanceGap(ctx, tx, id, release, head, reports, scoredAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// recheckLimit bounds how many published gaps one promotion re-checks, and so
// the forge ancestry calls it makes.
const recheckLimit = 200

// unverifiedMergedGaps lists the gaps left published whose proposal was
// merged by a commit that the served head still contains.
func (s *Service) unverifiedMergedGaps(ctx context.Context, head string) ([]string, error) {
	type pair struct{ gap, merge string }
	var pairs []pair
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT g.id::text, l.merge_sha FROM gap_reports g
            JOIN proposals p ON p.workspace_id=g.workspace_id AND g.id = ANY(p.gap_ids) AND p.approval_status='merged'
            JOIN proposal_merge_links l ON (l.workspace_id,l.proposal_id)=(p.workspace_id,p.id)
            WHERE g.workspace_id=$1 AND g.state=$2 ORDER BY 1,2 LIMIT $3`, s.Workspace, domain.StatePublished, recheckLimit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p pair
			if err := rows.Scan(&p.gap, &p.merge); err != nil {
				return err
			}
			pairs = append(pairs, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	served := map[string]bool{}
	var out []string
	for _, p := range pairs {
		contained, known := served[p.merge]
		if !known {
			// A re-check is best effort: a forge error skips the gap until
			// the next promotion instead of failing this one.
			if contained, err = s.Forge.IsAncestor(ctx, p.merge, head); err != nil {
				slog.WarnContext(ctx, "publication: gap re-check skipped", "workspace", s.Workspace, "gap", p.gap, "error", err)
				contained = false
			}
			served[p.merge] = contained
		}
		if contained && (len(out) == 0 || out[len(out)-1] != p.gap) {
			out = append(out, p.gap)
		}
	}
	return out, nil
}

func (s *Service) reconcileMatch(ctx context.Context, tx pgx.Tx, release, head string, match mergeMatch, reports [2]evaluations.Report, scoredAt time.Time) error {
	// A reviewer may have declined the proposal since the matches were
	// listed (pendingMappings already skips one declined before). A declined
	// proposal is never captured as merged; the row lock keeps a concurrent
	// decline from interleaving.
	var declined bool
	if err := tx.QueryRow(ctx, `SELECT approval_status='rejected' FROM proposals WHERE workspace_id=$1 AND id=$2 FOR UPDATE`,
		s.Workspace, match.item.id).Scan(&declined); err != nil || declined {
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO proposal_merge_links(workspace_id,proposal_id,pr_number,merge_sha,release_id,head_sha)
        VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, s.Workspace, match.item.id, match.pr.Number, match.pr.MergeSHA, release, match.pr.HeadSHA)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	var ids []string
	if err := tx.QueryRow(ctx, `UPDATE proposals SET approval_status='merged',updated_at=now() WHERE workspace_id=$1 AND id=$2
        AND approval_status<>'rejected' RETURNING gap_ids::text[]`, s.Workspace, match.item.id).Scan(&ids); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.advanceGap(ctx, tx, id, release, head, reports, scoredAt); err != nil {
			return err
		}
	}
	_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication", Action: "reconciled-pr", ObjectType: "proposal", ObjectID: match.item.id,
		Revision: head, Details: map[string]any{"pr": match.pr.Number, "merge": match.pr.MergeSHA, "release": release}})
	return err
}

func (s *Service) advanceGap(ctx context.Context, tx pgx.Tx, id, release, head string, reports [2]evaluations.Report, scoredAt time.Time) error {
	var state string
	var targets []string
	err := tx.QueryRow(ctx, `SELECT state,ARRAY(SELECT case_id FROM gap_retrieval_cases c WHERE c.workspace_id=g.workspace_id AND c.gap_id=g.id AND c.created_at<=$3)
        FROM gap_reports g WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, s.Workspace, id, scoredAt).Scan(&state, &targets)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrIdentity
	}
	if err != nil {
		return err
	}
	for _, next := range []string{domain.StateAccepted, domain.StatePublished, domain.StateVerified} {
		if !domain.CanTransition(state, next) {
			continue
		}
		proof, comparison := "", ""
		if next == domain.StateVerified {
			// A gap is verified by the proof its claim needs: a gap with an
			// explicit execution link only by execution proof, never by
			// retrieval alone (execution replay). Without proof it stays published.
			var err error
			proof, comparison, err = s.proofFor(ctx, tx, release, id, reports, targets)
			if err != nil {
				return err
			}
			if proof == "" {
				break
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE gap_reports SET state=$3,proof_kind=coalesce(NULLIF($4,''),proof_kind),updated_at=now()
            WHERE workspace_id=$1 AND id=$2`, s.Workspace, id, next, proof); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO gap_events(id,workspace_id,gap_id,from_state,to_state,actor,reason,correlation_id)
            VALUES ($1,$2,$3,$4,$5,'publication','forge-confirmed release',$6)`, uuid.NewString(), s.Workspace, id, state, next, head); err != nil {
			return err
		}
		if next == domain.StateVerified {
			// Proof is bound to the release that was evaluated. A later rollback or
			// quarantine changes this row, never the gap lifecycle.
			if _, err := tx.Exec(ctx, `INSERT INTO gap_release_effects(workspace_id,gap_id,release_id,proof_kind,effect,comparison_id)
                VALUES ($1,$2,$3,$4,'effective',NULLIF($5,'')::uuid) ON CONFLICT DO NOTHING`, s.Workspace, id, release, proof, comparison); err != nil {
				return err
			}
		}
		state = next
	}
	return nil
}

// PinProposal records the base SHA a proposal was prepared against. A
// different base already pinned returns ErrStale.
func (s *Service) PinProposal(ctx context.Context, id, base string) error {
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE proposals SET forge_base_sha=$3 WHERE workspace_id=$1 AND id=$2
            AND (forge_base_sha IS NULL OR forge_base_sha=$3)`, s.Workspace, id, base)
		if err == nil && tag.RowsAffected() != 1 {
			return ErrStale
		}
		return err
	})
	return wrapOp("pin proposal base", err)
}

// ReviewPR resolves the forge state of the exact persisted PR mapping.
func (s *Service) ReviewPR(ctx context.Context, id string) (publish.PullRequest, error) {
	if _, err := s.head(ctx); err != nil {
		return publish.PullRequest{}, err
	}
	item, err := s.getMapping(ctx, id)
	if err != nil {
		return publish.PullRequest{}, err
	}
	return s.exactPR(ctx, item)
}

func (s *Service) recordMappingMismatch(ctx context.Context, id string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE proposals SET approval_status='changes-requested'
            WHERE workspace_id=$1 AND id=$2 AND approval_status IN ('open','approved')`, s.Workspace, id)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication", Action: "pr-mapping-mismatch", ObjectType: "proposal", ObjectID: id})
		return err
	})

}
