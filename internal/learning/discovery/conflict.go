package discovery

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/jackc/pgx/v5"
)

// Claim conflicts (knowledge lifecycle) are one more detector kind on the shared candidate
// machinery, like source drift. The conflict itself, its identity and its
// authority resolution are decided and stored by internal/governance. This
// file only turns each distinct unresolved conflict into one learning
// candidate, so the shared eligibility, quota, outbox and gap creation apply
// and no second pipeline exists. A candidate is a hypothesis: it publishes
// nothing and it never picks a winner.
const (
	// ConflictTask is the task kind of every conflict candidate.
	ConflictTask = "knowledge-conflict"
	// ConflictActor is the identity recorded on a conflict signal.
	ConflictActor = "knowledge-scan"
	// ConflictPage bounds the conflicts read per call.
	ConflictPage   = 100
	conflictPrefix = "kb://conflict/"
)

// ConflictResult reports one ScanConflicts call. Counts only.
type ConflictResult struct {
	Read              int
	CandidatesCreated int
	BecameEligible    int
	Retired           int
	More              bool
}

// ScanConflicts attaches each open or acknowledged conflict that has no
// candidate yet to a candidate keyed by the conflict signature, so a conflict
// makes one candidate and, through the shared outbox, one gap. It is idempotent:
// the conflict id is the event id, which attaches once. A conflict that was
// resolved before it was linked has its unlinked candidate retired.
func (s *Service) ScanConflicts(ctx context.Context) (ConflictResult, error) {
	var res ConflictResult
	if s == nil || s.DB == nil || s.WorkspaceID == "" {
		return res, ErrNotConfigured
	}
	if !s.Settings.Enabled {
		return res, ErrDisabled
	}
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		res = ConflictResult{}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-conflicts:"+s.WorkspaceID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.id::text, c.signature FROM claim_conflicts c
			WHERE c.workspace_id=$1 AND c.status IN ('open','acknowledged')
			  AND NOT EXISTS (SELECT 1 FROM candidate_signals x WHERE x.workspace_id=c.workspace_id AND x.event_id=c.id AND x.detector_version=$2)
			ORDER BY c.first_seen_at, c.id LIMIT $3`, s.WorkspaceID, learning.DetectorVersion, ConflictPage+1)
		if err != nil {
			return err
		}
		type pending struct{ id, signature string }
		var list []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.id, &p.signature); err != nil {
				rows.Close()
				return err
			}
			list = append(list, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(list) > ConflictPage {
			list, res.More = list[:ConflictPage], true
		}
		for _, p := range list {
			res.Read++
			sig := learning.Signal{Kind: learning.KindConflict, Reason: learning.ReasonConflictUnresolved, TaskKind: ConflictTask,
				Entity: conflictPrefix + p.signature, Release: "unknown", RunID: "conflict-" + p.id, ActorID: ConflictActor, EventID: p.id,
				OccurredAt: now, Counted: true, Severity: learning.SeverityHigh}
			g := learning.GroupBySignature([]learning.Signal{sig})[0]
			out, err := s.applyGroup(ctx, tx, g, now)
			if err != nil {
				return err
			}
			if out.created {
				res.CandidatesCreated++
			}
			if out.eligible {
				res.BecameEligible++
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE learning_candidates lc SET status='expired', expired_at=$3, updated_at=$3,
			reason_codes=array_append(reason_codes,'conflict_resolved')
			FROM claim_conflicts c WHERE lc.workspace_id=$1 AND lc.kind='knowledge-conflict' AND lc.detector_version=$2 AND lc.status IN ('observed','eligible')
			  AND c.workspace_id=lc.workspace_id AND lc.entity = $4 || c.signature AND c.status='resolved'
			  AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(lc.workspace_id,lc.id))`,
			s.WorkspaceID, learning.DetectorVersion, now, conflictPrefix)
		if err != nil {
			return err
		}
		res.Retired = int(tag.RowsAffected())
		if res.Retired > 0 {
			_, err = audit.Append(ctx, tx, s.WorkspaceID, audit.Event{Actor: GapActor, Action: "learning-conflict-candidates-retired", ObjectType: "learning_candidate",
				Details: map[string]any{"count": res.Retired}})
		}
		return err
	})
	if err != nil {
		return ConflictResult{}, fmt.Errorf("retire conflict candidates: %w", err) // rolled back: nothing changed
	}
	return res, nil
}

var safeValue = regexp.MustCompile(`^[A-Za-z0-9_.:/,-]{1,64}$`)

// conflictReport builds the gap of a conflict candidate from the stored
// conflict. Claim values appear only when they are plain identifiers, and every
// reference is a knowledge URI. The text states what is known and what is
// not: it never says which value is true unless configured precedence does.
func (s *Service) conflictReport(ctx context.Context, workspace string, c learning.Candidate, _ Settings) (domain.GapReport, error) {
	signature := strings.TrimPrefix(c.Entity, conflictPrefix)
	var predicate, entity, resolution, reason, scope string
	var uris, owners, targets []string
	var claimIDs []string
	var release, preferred string
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT predicate, entity, resolution, reason_code, scope, knowledge_uris, owners, target_uris, claim_ids::text[], last_release_id::text,
			coalesce(preferred_claim_id::text,'') FROM claim_conflicts WHERE workspace_id=$1 AND signature=$2`, workspace, signature).
			Scan(&predicate, &entity, &resolution, &reason, &scope, &uris, &owners, &targets, &claimIDs, &release, &preferred)
	})
	if err != nil {
		return domain.GapReport{}, fmt.Errorf("read conflict: %w", err)
	}
	type line struct {
		uri, value, origin string
		rank               int
	}
	var lines []line
	err = s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT knowledge_uri, normalized_value, origin, authority_rank FROM knowledge_claims
			WHERE workspace_id=$1 AND release_id=$2::uuid AND id = ANY($3::uuid[]) ORDER BY authority_rank DESC, knowledge_uri, id`, workspace, release, claimIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.uri, &l.value, &l.origin, &l.rank); err != nil {
				return err
			}
			lines = append(lines, l)
		}
		return rows.Err()
	})
	if err != nil {
		return domain.GapReport{}, fmt.Errorf("read conflict claims: %w", err)
	}
	var parts []string
	for _, l := range lines {
		value := "[value]"
		if safeValue.MatchString(l.value) {
			value = l.value
		}
		parts = append(parts, fmt.Sprintf("%s states %s (origin %s, authority rank %d)", learning.SafeEntity(l.uri), value, l.origin, l.rank))
	}
	observed := fmt.Sprintf("Approved knowledge disagrees about %s of %s. %s. The disagreement is deterministic and was found by comparing claims with the same entity, predicate and overlapping scope and validity.",
		predicate, entity, strings.Join(parts, "; "))
	var expected string
	if resolution == "correction-candidate" {
		observed += " Configured authority precedence names the highest-ranked claim as authoritative."
		expected = "Items that state a different value match the authoritative source value, shown by a verified quote from pinned authoritative evidence. A reviewer must approve the change."
	} else {
		observed += fmt.Sprintf(" No configured precedence decides it (%s). Owner: %s.", reason, strings.Join(owners, ","))
		expected = "Do not choose a value. Escalate to the owner. Propose a change only if pinned authoritative evidence decides it, and abstain otherwise."
	}
	var refs []string
	for _, u := range uris {
		if safe := learning.SafeEntity(u); safe != learning.EntityNone && len(refs) < 20 {
			refs = append(refs, safe)
		}
	}
	task := learning.SafeTask(ConflictTask)
	return domain.GapReport{
		WorkspaceID:   workspace,
		AgentRunID:    "conflict-" + c.ID,
		TaskKind:      task,
		Category:      domain.CategoryContradiction,
		Summary:       clipText(fmt.Sprintf("Conflict: %s of %s differs between approved items (%s)", predicate, entity, resolution), 480),
		Observed:      clipText(observed, 3900),
		Expected:      expected,
		KnowledgeRefs: refs,
		ClientEventID: ClientEventID(c.ID),
		Severity:      string(learning.SeverityHigh),
	}, nil
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
