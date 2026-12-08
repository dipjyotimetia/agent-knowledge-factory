package feedback

import (
	"context"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/jackc/pgx/v5"
)

// ScopeRef names the scope a consumer asks for. A curator attempt that may
// change workspace knowledge asks for the workspace scope and sees nothing
// narrower: a personal preference, a task note and a team observation are never
// offered to it.
type ScopeRef struct {
	Kind Scope
	ID   string
}

// Workspace is the scope of workspace knowledge.
func Workspace(id string) ScopeRef { return ScopeRef{Kind: ScopeWorkspace, ID: id} }

// Relevant is one observation offered to an attempt. It is untrusted text and
// never evidence.
type Relevant struct {
	ID           string `json:"id"`
	KnowledgeURI string `json:"knowledge_uri"`
	Revision     string `json:"observed_release"`
	Observation  string `json:"observation"`
	// Via says why it is relevant: ref (exact knowledge URI), candidate (an
	// explicit link from the gap's learning candidate) or run (a run the
	// submitting actor owns).
	Via   string         `json:"via"`
	Class Classification `json:"classification"`
}

// ListRelevantFeedback returns at most 20 observations in stable order that an
// attempt may use as leads. Relevance is exact: the observation names one of
// the knowledge refs at the release, or the gap's learning candidate links it
// explicitly, or it came from a run in runIDs that its own actor owns. An
// observation that expired, was dismissed, is queued, failed the injection
// screen, lost its text to retention or is not a durable correction in the
// requested scope is skipped. So is one whose earlier proposal was merged (the
// correction is in a later release), and one whose earlier proposal is still
// open or was rejected, unless this attempt holds authoritative evidence that
// proposal did not: the same feedback cannot produce another proposal without
// new evidence.
// Nothing is marked consumed.
func (s Store) ListRelevantFeedback(ctx context.Context, workspace, attemptID string, scope ScopeRef, knowledgeRefs, runIDs []string, release string) ([]Relevant, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	var out []Relevant
	err := s.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.RelevantTx(ctx, tx, workspace, attemptID, scope, knowledgeRefs, runIDs, release)
		return err
	})
	if err != nil {
		return out, fmt.Errorf("list relevant feedback: %w", err)
	}
	return out, nil
}

// RelevantTx is ListRelevantFeedback inside the caller's transaction, so an
// attempt can record its selection atomically.
func (s Store) RelevantTx(ctx context.Context, tx pgx.Tx, workspace, attemptID string, scope ScopeRef, knowledgeRefs, runIDs []string, release string) ([]Relevant, error) {
	if scope.Kind != ScopeWorkspace || scope.ID != workspace || release == "" {
		return nil, nil
	}
	if len(knowledgeRefs) > 100 {
		knowledgeRefs = knowledgeRefs[:100]
	}
	if len(runIDs) > 100 {
		runIDs = runIDs[:100]
	}
	var digests []string
	if attemptID != "" {
		// Only authoritative sources count as new evidence. A secondary note
		// that changed is not a reason to reuse feedback.
		rows, err := tx.Query(ctx, `SELECT DISTINCT e.digest FROM attempt_evidence e
			JOIN source_snapshots n ON (n.workspace_id,n.id)=(e.workspace_id,e.snapshot_id)
			WHERE e.workspace_id=$1 AND e.attempt_id::text=$2 AND n.classification IN ('contract','policy') ORDER BY e.digest`, workspace, attemptID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				rows.Close()
				return nil, err
			}
			digests = append(digests, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if digests == nil {
		digests = []string{}
	}
	if knowledgeRefs == nil {
		knowledgeRefs = []string{}
	}
	if runIDs == nil {
		runIDs = []string{}
	}
	// Runs among runIDs and their owners. A run counts for feedback its owner
	// left, as it did when this was a join on the run summaries.
	owners, err := experience.RunOwners(ctx, tx, workspace, runIDs)
	if err != nil {
		return nil, fmt.Errorf("read run owners: %w", err)
	}
	ownedRuns, ownerActors := make([]string, 0, len(owners)), make([]string, 0, len(owners))
	for run, actor := range owners {
		ownedRuns, ownerActors = append(ownedRuns, run), append(ownerActors, actor)
	}
	now := s.now()
	rows, err := tx.Query(ctx, `SELECT f.id::text, f.knowledge_uri, f.revision, f.observation,
		CASE WHEN f.knowledge_uri = ANY($3::text[]) THEN 'ref' WHEN cand.hit THEN 'candidate' ELSE 'run' END,
		`+classColumns+`
		FROM feedback f
		JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
		CROSS JOIN LATERAL (SELECT EXISTS(
			SELECT 1 FROM investigation_attempts a
			JOIN candidate_gap_links l ON (l.workspace_id,l.gap_id)=(a.workspace_id,a.gap_id)
			JOIN candidate_signals s ON (s.workspace_id,s.candidate_id)=(l.workspace_id,l.candidate_id)
			WHERE a.workspace_id=f.workspace_id AND a.id::text=$2 AND split_part(f.source_event_id,'#',1) = s.event_id::text) AS hit) cand
		WHERE f.workspace_id=$1 AND f.screen='clean' AND f.content_removed_at IS NULL AND f.observation <> '' AND f.revision=$5
		  AND c.kind IN ('domain-correction','procedure-correction','data-access-correction')
		  AND c.scope=$6 AND c.scope_id=$7 AND c.status IN ('classified','linked')
		  AND c.valid_from <= $8 AND (c.valid_until IS NULL OR c.valid_until > $8)
		  AND (f.knowledge_uri = ANY($3::text[]) OR cand.hit
		       OR (f.agent_run_id = ANY($4::text[]) AND f.actor_id <> 'unknown' AND (
		            EXISTS(SELECT 1 FROM unnest($11::text[],$12::text[]) AS r(run_id,actor_id) WHERE r.run_id=f.agent_run_id AND r.actor_id=f.actor_id)
		            OR EXISTS(SELECT 1 FROM gap_reports g WHERE g.workspace_id=f.workspace_id AND g.agent_run_id=f.agent_run_id AND g.agent_id='actor:'||f.actor_id))))
		  AND NOT EXISTS (SELECT 1 FROM proposal_feedback_links l WHERE l.workspace_id=f.workspace_id AND l.feedback_id=f.id
		       AND l.proposal_id::text <> $2 AND (l.disposition = 'merged' OR (l.disposition IN ('cited','rejected') AND l.evidence_digests @> $9::text[])))
		ORDER BY f.created_at, f.id LIMIT $10`,
		workspace, attemptID, knowledgeRefs, runIDs, release, string(scope.Kind), scope.ID, now, digests, MaxRelevant, ownedRuns, ownerActors)
	if err != nil {
		return nil, fmt.Errorf("query relevant feedback: %w", err)
	}
	defer rows.Close()
	var out []Relevant
	for rows.Next() {
		var r Relevant
		var kind, sc, authority, status, classifier string
		if err := rows.Scan(&r.ID, &r.KnowledgeURI, &r.Revision, &r.Observation, &r.Via,
			&r.Class.Seq, &kind, &sc, &r.Class.ScopeID, &r.Class.ValidFrom, &r.Class.ValidUntil, &authority, &r.Class.Reason, &status, &classifier,
			&r.Class.Version, &r.Class.CreatedAt); err != nil {
			return nil, err
		}
		r.Class.Kind, r.Class.Scope, r.Class.Authority = Kind(kind), Scope(sc), Authority(authority)
		r.Class.Status, r.Class.Classifier = Status(status), Classifier(classifier)
		out = append(out, r)
	}
	return out, rows.Err()
}

// classColumns are the classification columns RelevantTx reads.
const classColumns = `c.seq, c.kind, c.scope, c.scope_id, c.valid_from, c.valid_until, c.authority, c.confidence_reason, c.status, c.classifier, c.classifier_version, c.created_at`
