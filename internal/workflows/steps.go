// Package workflows turns a gap into a pull request through the
// investigation workflow. Publication happens only after a verified merge
// commit, in the publication service.
package workflows

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/jackc/pgx/v5"
)

// ReviewSignal is what a human did. The alias keeps Temporal payloads identical
// to domain.ReviewSignal.
type ReviewSignal = domain.ReviewSignal

// Steps are the side effects of curation.
type Steps struct {
	Workspace string
	Gaps      *gaps.Service
	DB        interface {
		WithWorkspace(ctx context.Context, workspaceID string, fn func(context.Context, pgx.Tx) error) error
	}
	Publication      *publication.Service
	Publisher        publish.Publisher
	Evidence         []curator.Evidence
	Rules            []curator.Rule
	MaxSourceFetches int
	// DataAccess is the contract policy (data-access contracts). The zero value is the default.
	DataAccess    dataaccess.Policy
	FetchEvidence EvidenceLoader
	// KnowledgeScan is the knowledge lifecycle claim, conflict and review scan of the active
	// release. Nil skips it.
	KnowledgeScan func(context.Context) error
	// Agentic is the bounded curator (the agentic curator) of an investigation attempt when
	// InvestigationActivities.Agentic is nil. The prepare step refuses to run
	// without one.
	Agentic *Agentic
	// Procedures identifies gaps made from mined procedures (procedure mining), so their
	// skills get the extra validation. Nil applies it to tagged skills only.
	Procedures ProcedureSource
	// AutoMerge is the workspace opt-in for non-skill memory. The zero value is
	// off. Skills and scripts never use it.
	AutoMerge publish.AutoMergePolicy
	// Feedback is the feedback classification store. Nil keeps feedback out of curation entirely:
	// nothing is offered, linked or captured.
	Feedback *feedback.Store
	// ReviewAttribution returns a verified forge identity for a human change in
	// a merged pull request. Nil labels every human change unknown.
	ReviewAttribution func(path, stage string) (actor string, ok bool)
}

// attempt is one investigation attempt's state. Steps holds only the
// long-lived dependencies and is shared by pointer; everything an attempt
// sets or appends lives here, in a value built fresh for each activity call
// by InvestigationActivities.attempt, so no attempt can see another's.
type attempt struct {
	steps *Steps
	in    investigation.Input
	// agentic is the bounded curator bound to the attempt's store.
	agentic *Agentic
	// evidence is the attempt's stored, access-checked evidence.
	evidence   []curator.Evidence
	loadCorpus func(context.Context) (string, map[string]string, error)
	// selectFeedback selects the attempt's feedback and records which
	// feedback and which trace it was offered.
	selectFeedback func(context.Context) ([]string, error)
	// feedbackIDs lists the feedback the attempt was offered.
	feedbackIDs func(context.Context) ([]string, error)
	// offered and cited are what this prepare call offered and what the
	// decision used as leads. They are linked with the proposal.
	offered []string
	cited   []string
}

// Prepared is a validated proposal that has not been published.
type Prepared struct {
	GapID    string
	Decision string
	State    string
	Proposal curator.Proposal
	Files    map[string]string
	PropID   string
	BaseSHA  string
}

// errNoAttempt means prepare ran outside an investigation attempt or without
// the bounded curator. Only InvestigationActivities builds such steps.
var errNoAttempt = errors.New("prepare needs an investigation attempt and the bounded curator")

// prepare runs the bounded curator for one investigation attempt, stores the
// proposal and moves the gap. It does not open a pull request: the
// investigation's open step does that.
func (t *attempt) prepare(ctx context.Context, gapID string) (Prepared, error) {
	s := t.steps
	if t.agentic == nil || t.in.AttemptID == "" {
		return Prepared{}, errNoAttempt
	}
	gap, err := s.Gaps.Status(ctx, s.Workspace, gapID)
	if err != nil {
		return Prepared{}, err
	}
	if gap.CanonicalID != "" {
		gapID = gap.CanonicalID
		gap, err = s.Gaps.Status(ctx, s.Workspace, gapID)
		if err != nil {
			return Prepared{}, err
		}
	}
	if domain.CanTransition(gap.State, domain.StateTriaged) {
		if _, err := s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateTriaged, "curator", "normalize"); err != nil {
			return Prepared{}, err
		}
		gap.State = domain.StateTriaged
	}
	if domain.CanTransition(gap.State, domain.StateInvestigating) {
		if _, err := s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateInvestigating, "curator", "collect evidence"); err != nil {
			return Prepared{}, err
		}
	}
	switch gap.State {
	case domain.StateInsufficientEvidence, domain.StateRejected, domain.StateCancelled, domain.StateFailed:
		return Prepared{GapID: gap.ID, Decision: "insufficient-evidence", State: gap.State}, nil
	case domain.StateProposalReady, domain.StateAwaitingReview, domain.StateAccepted, domain.StatePublished, domain.StateVerified:
		return t.loadPrepared(ctx, gap)
	}
	if s.MaxSourceFetches > 0 && len(t.evidence) > s.MaxSourceFetches {
		return Prepared{}, errors.New("source fetch budget exceeded")
	}
	base, files, err := t.proposalCorpus(ctx)
	if err != nil {
		return Prepared{}, err
	}
	if t.selectFeedback != nil {
		// Selecting the attempt's feedback also records which feedback and which
		// trace the attempt was offered. The curator reads them by id.
		if _, err = t.selectFeedback(ctx); err != nil {
			return Prepared{}, err
		}
	}
	if t.feedbackIDs != nil {
		if t.offered, err = t.feedbackIDs(ctx); err != nil {
			return Prepared{}, err
		}
	}
	decision, err := t.investigate(ctx, gap, base, files)
	if err != nil {
		return Prepared{}, err
	}
	t.cited = citedFeedback(decision, t.offered)
	return t.finishPrepare(ctx, gapID, base, files, decision.Proposal())
}

// citedFeedback is what a decision used as leads. The deterministic extractor
// writes the text of up to five offered observations into its claim, so those
// count as used. A model decision names its own, already validated against the
// offered set.
func citedFeedback(d curator.ProposalDecision, offered []string) []string {
	if d.Method == "model" {
		return d.FeedbackIDs
	}
	if len(offered) > 5 {
		return offered[:5]
	}
	return offered
}

// finishPrepare moves the gap and stores the proposal for any curator result.
func (t *attempt) finishPrepare(ctx context.Context, gapID, base string, files map[string]string, prop curator.Proposal) (Prepared, error) {
	s := t.steps
	if _, err := s.Gaps.Status(ctx, s.Workspace, gapID); err != nil {
		return Prepared{}, err
	}
	prop = curator.Screen(files, prop, 0)
	if prop.Decision == curator.DecisionRetire {
		if err := curator.Validate(curator.Request{Files: files}, prop); err != nil {
			prop = curator.Proposal{Decision: curator.DecisionInsufficient, Conflicts: []string{"retire-rejected"}}
		}
	}
	prepared := Prepared{GapID: gapID, Decision: prop.Decision, Proposal: prop, Files: files, BaseSHA: base}
	if prop.Decision == curator.DecisionUpdate || prop.Decision == curator.DecisionCreateSkill {
		err := s.vetProposedSkills(ctx, prepared)
		switch {
		case errors.Is(err, errInvalidProcedureSkill):
			prop = curator.Proposal{Decision: curator.DecisionInsufficient, Conflicts: []string{"invalid-procedure-skill: " + err.Error()}}
			prepared = Prepared{GapID: gapID, Decision: prop.Decision, Proposal: prop, Files: files, BaseSHA: base}
		case err != nil:
			return Prepared{}, err
		}
	}
	if !actionable(prop.Decision) {
		reason := prop.Decision
		if len(prop.Conflicts) > 0 {
			reason = strings.Join(prop.Conflicts, "; ")
		}
		next, err := s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateInsufficientEvidence, "curator", reason)
		if err != nil {
			return Prepared{}, err
		}
		if transientAbstain(prop.Conflicts) {
			// The provider or the budget stopped this attempt, not the evidence.
			// The stop stays in the gap history, and the gap returns to triaged
			// so a later attempt can be enqueued for it.
			next, err = s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateTriaged, "curator", "transient abstention, requeueable")
			if err != nil {
				return Prepared{}, err
			}
		}
		prepared.State = next.State
		return prepared, nil
	}
	prepared.PropID = t.in.AttemptID
	if err := t.upsertProposal(ctx, prepared); err != nil {
		return Prepared{}, err
	}
	current, err := s.Gaps.Status(ctx, s.Workspace, gapID)
	if err != nil {
		return Prepared{}, err
	}
	if domain.CanTransition(current.State, domain.StateProposalReady) {
		if _, err := s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateProposalReady, "curator", "evidence grounded"); err != nil {
			return Prepared{}, err
		}
		current.State = domain.StateProposalReady
	}
	prepared.State = current.State
	return prepared, nil
}

// transientAbstain reports whether the curator stopped for a reason that says
// nothing about the evidence: the model was unavailable, a budget ran out, or
// the model reported that the environment is broken. An environment problem
// repeats until an operator fixes it, so retryableAbstain leaves it out.
func transientAbstain(conflicts []string) bool {
	for _, c := range conflicts {
		for _, reason := range []string{curator.ReasonModelUnavailable, curator.ReasonBudget, curator.ReasonEnvironment} {
			if c == reason || strings.HasPrefix(c, reason+":") {
				return true
			}
		}
	}
	return false
}

// retryableAbstain reports whether infrastructure cut the attempt short: the
// provider stayed unavailable or rate limited, or the wall time ran out. The
// drain retries those. An exhausted token or call budget and a provider
// refusal would repeat, so they wait for an operator.
func retryableAbstain(conflicts []string) bool {
	for _, c := range conflicts {
		switch c {
		case curator.ReasonModelUnavailable + ":" + curator.DetailProviderUnavailable,
			curator.ReasonBudget + ":" + curator.ExhaustedWall:
			return true
		}
	}
	return false
}

func (t *attempt) upsertProposal(ctx context.Context, prepared Prepared) error {
	s := t.steps
	if s.DB == nil {
		return nil
	}
	edits, err := json.Marshal(prepared.Proposal.Edits)
	if err != nil {
		return err
	}
	claims, err := json.Marshal(prepared.Proposal.Claims)
	if err != nil {
		return err
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		revisions, err := json.Marshal(prepared.Proposal.SourceRevisions)
		if err != nil {
			return err
		}
		conflicts, err := json.Marshal(prepared.Proposal.Conflicts)
		if err != nil {
			return err
		}
		if prepared.Proposal.SourceRevisions == nil {
			revisions = []byte("[]")
		}
		if prepared.Proposal.Conflicts == nil {
			conflicts = []byte("[]")
		}
		diff := editDiff(prepared.Proposal)
		paths := prepared.Proposal.TargetPaths
		if paths == nil {
			paths = []string{}
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO proposals (
				id, workspace_id, gap_ids, source_revisions, target_paths, diff, edits,
				claim_evidence_map, conflicts, risk_level, approval_status, decision
			) VALUES (
				$1, $2, ARRAY[$3]::uuid[], $4, $5, $6, $7, $8, $9, $10, 'draft', $11
			)
			ON CONFLICT (id) DO UPDATE SET
				edits = EXCLUDED.edits,
				claim_evidence_map = EXCLUDED.claim_evidence_map,
				target_paths = EXCLUDED.target_paths,
				source_revisions = EXCLUDED.source_revisions,
				diff = EXCLUDED.diff,
				conflicts = EXCLUDED.conflicts,
				decision = EXCLUDED.decision,
				updated_at = now()
		`, prepared.PropID, s.Workspace, prepared.GapID, revisions, paths, diff, edits, claims, conflicts,
			prepared.Proposal.Risk, prepared.Decision)
		if err != nil {
			return err
		}
		if prepared.Decision == curator.DecisionRetire {
			if _, err = audit.Append(ctx, tx, s.Workspace, audit.Event{
				Actor: "curator", Action: "knowledge-retire-proposed", ObjectType: "proposal", ObjectID: prepared.PropID,
				Details: map[string]any{"paths": len(paths), "signoff": curator.SignOffRequired(prepared.Proposal)},
			}); err != nil {
				return err
			}
		}
		if s.Feedback == nil {
			return err
		}
		// The links commit with the proposal or not at all. A retry of this
		// step adds none, and feedback this proposal did not use is untouched.
		_, err = s.Feedback.LinkProposalTx(ctx, tx, s.Workspace, feedback.LinkInput{
			ProposalID: prepared.PropID, AttemptID: t.in.AttemptID, GapID: prepared.GapID,
			Offered: t.offered, Cited: t.cited, AffectedPaths: paths,
			EvidenceDigests: authoritativeDigests(t.evidence), SourceDigests: sourceDigests(prepared.Proposal),
		})
		return err
	})
}

func authoritativeDigests(evidence []curator.Evidence) []string {
	var out []string
	for _, ev := range evidence {
		if curator.Authoritative(ev) && ev.Digest != "" {
			out = append(out, ev.Digest)
		}
	}
	return out
}

func sourceDigests(prop curator.Proposal) []string {
	var out []string
	for _, src := range prop.SourceRevisions {
		if src.Digest != "" {
			out = append(out, src.Digest)
		}
	}
	return out
}

func (t *attempt) loadPrepared(ctx context.Context, gap domain.Gap) (Prepared, error) {
	s := t.steps
	base, files, err := t.proposalCorpus(ctx)
	if err != nil {
		return Prepared{}, err
	}
	if s.DB == nil {
		return Prepared{}, fmt.Errorf("proposal for %s is not stored", gap.ID)
	}
	var prop curator.Proposal
	var propID string
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// Everything the gates read is loaded: risk, source revisions and
		// conflicts feed the auto-merge gate when the pull request is opened.
		var edits, claims, revisions, conflicts []byte
		scanErr := tx.QueryRow(ctx, `
			SELECT id, decision, edits, claim_evidence_map, risk_level, source_revisions, conflicts, target_paths
			FROM proposals
			WHERE $1 = ANY(gap_ids) AND ($2='' OR id::text=$2)
			ORDER BY created_at DESC
			LIMIT 1
		`, gap.ID, t.in.AttemptID).Scan(&propID, &prop.Decision, &edits, &claims, &prop.Risk, &revisions, &conflicts, &prop.TargetPaths)
		if scanErr != nil {
			return scanErr
		}
		for _, field := range []struct {
			raw []byte
			out any
		}{{edits, &prop.Edits}, {claims, &prop.Claims}, {revisions, &prop.SourceRevisions}, {conflicts, &prop.Conflicts}} {
			if err := json.Unmarshal(field.raw, field.out); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{GapID: gap.ID, Decision: prop.Decision, State: gap.State, Proposal: prop, Files: files, PropID: propID, BaseSHA: base}, nil
}

func actionable(decision string) bool {
	return decision == curator.DecisionUpdate || decision == curator.DecisionCreateSkill || decision == curator.DecisionRetire
}

// nonSkillMerger is the only forge method that may request auto-merge.
// publish.Publisher does not include it, so a memory forge and every other
// publisher cannot reach it.
type nonSkillMerger interface {
	RequestNonSkillAutoMerge(context.Context, publish.AutoMergeRequest) (publish.AutoMergeResult, error)
}

// considerAutoMerge runs after a pull request exists. evalPassed is true only
// when the publication gate or the retrieval suite already accepted the tree.
// A refusal is audited and does not fail the open. With the opt-in off it
// still runs for a pull request this workspace armed earlier, so the forge
// disarms it.
func (s *Steps) considerAutoMerge(ctx context.Context, prepared Prepared, number int, head string, evalPassed bool) {
	s.considerAutoMergeMode(ctx, prepared, number, head, evalPassed, false)
}

// considerAutoMergeMode is considerAutoMerge. With noArm the forge never arms
// the pull request: it only re-runs the gates on one that is already armed
// and disarms it when a gate fails or its head has moved.
func (s *Steps) considerAutoMergeMode(ctx context.Context, prepared Prepared, number int, head string, evalPassed, noArm bool) {
	if s == nil || number <= 0 {
		return
	}
	if !s.AutoMerge.Enabled && !s.mayBeArmed(ctx, prepared.PropID) {
		return
	}
	if s.autoMergeBarred(ctx, prepared.PropID) {
		// A declined proposal, or a pull request adopted without an
		// evaluation, is never armed. With the opt-in on, GitHub may hold
		// an arm the audit log does not show (a lost response), so the
		// disarm is always tried; with it off, only one armed earlier.
		if s.AutoMerge.Enabled || s.mayBeArmed(ctx, prepared.PropID) {
			// A failed disarm is audited by disarmAutoMerge, and the review
			// check tries again; the open itself goes ahead.
			if err := s.disarmAutoMerge(ctx, prepared.PropID, number); err != nil {
				slog.WarnContext(ctx, "auto-merge disarm failed", "proposal", prepared.PropID, "pr", number, "error_type", fmt.Sprintf("%T", err))
			}
		}
		return
	}
	merger, ok := s.Publisher.(nonSkillMerger)
	if !ok {
		s.auditAutoMerge(ctx, prepared.PropID, publish.AutoMergeResult{Action: "refused", Reason: "forge", Number: number})
		return
	}
	// Evidence is pinned when every recorded source names its location,
	// revision and digest, and there is at least one.
	// A retirement cites only the pinned tree, which is not a source, so it
	// never counts as pinned evidence: a model's retire needs a person.
	evidence := len(prepared.Proposal.SourceRevisions) > 0
	for _, src := range prepared.Proposal.SourceRevisions {
		if src.Digest == "" || src.Location == "" || src.Revision == "" {
			evidence = false
		}
	}
	res, err := merger.RequestNonSkillAutoMerge(ctx, publish.AutoMergeRequest{
		Policy: s.AutoMerge, Number: number, HeadSHA: head, Decision: prepared.Decision,
		EvalPassed: evalPassed, EvidencePinned: evidence, Contradictions: len(prepared.Proposal.Conflicts),
		Risk: prepared.Proposal.Risk, NeedsConfirmation: len(curator.AckSentences(prepared.Proposal.Claims)) > 0,
		Blocked: s.withdrawnOrQuarantined(ctx), NoArm: noArm,
	})
	if err != nil {
		res = publish.AutoMergeResult{Action: "refused", Reason: "forge", Number: number}
	}
	if noArm && res.Action == "refused" && res.Reason == "parked" {
		// Nothing was armed and nothing changed: auditing it would add a
		// refusal on every parked check.
		return
	}
	s.auditAutoMerge(ctx, prepared.PropID, res)
}

// considerStoredAutoMerge retries the non-skill gate for a pull request that
// was opened before its checks were green. It reads the stored decision, the
// stored source revisions and the head the pull request had when it was
// evaluated and opened. The forge refuses with stale-head when the pull request
// has moved since, and disarms it if it was armed, so a commit pushed after the
// evaluation is never auto-merged.
func (s *Steps) considerStoredAutoMerge(ctx context.Context, proposalID string, number int) {
	s.considerStored(ctx, proposalID, number, false)
}

// considerParkedAutoMerge re-checks the pull request of a parked review. It
// never arms it, but a pull request that is still armed gets every gate again,
// so a head pushed after the evaluation, a withdrawal or a failed check
// disarms it.
func (s *Steps) considerParkedAutoMerge(ctx context.Context, proposalID string, number int) {
	s.considerStored(ctx, proposalID, number, true)
}

func (s *Steps) considerStored(ctx context.Context, proposalID string, number int, noArm bool) {
	if s == nil || s.DB == nil || proposalID == "" {
		return
	}
	// With the opt-in off only a pull request this proposal armed needs the
	// forge (to disarm it); anything else would audit a refusal every check.
	if !s.AutoMerge.Enabled && !s.mayBeArmed(ctx, proposalID) {
		return
	}
	var decision, head, risk string
	var storedNumber, conflicts int
	var sources, claimMap []byte
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT decision, coalesce(head_sha, ''), coalesce(git_pr_number, 0), coalesce(jsonb_array_length(conflicts), 0),
			       coalesce(source_revisions, '[]'::jsonb),
			       risk_level, coalesce(claim_evidence_map, '[]'::jsonb)
			FROM proposals WHERE workspace_id=$1 AND id=$2`, s.Workspace, proposalID).Scan(&decision, &head, &storedNumber, &conflicts, &sources, &risk, &claimMap)
	})
	if err != nil {
		// The next review check retries the gate.
		slog.WarnContext(ctx, "auto-merge proposal unreadable; gate not retried", "proposal", proposalID, "error_type", fmt.Sprintf("%T", err))
		return
	}
	if storedNumber != number {
		s.auditAutoMerge(ctx, proposalID, publish.AutoMergeResult{Action: "refused", Reason: "stale-head", Number: number})
		return
	}
	// An empty stored head still reaches the forge, which refuses it as
	// head-unpinned and disarms the pull request if it was armed.
	prop := curator.Proposal{Decision: decision, Risk: risk}
	// Claims that cannot be read are treated as needing confirmation.
	if err := json.Unmarshal(claimMap, &prop.Claims); err != nil {
		prop.Claims = []curator.Claim{{Ack: []string{"unreadable claim record"}}}
	}
	for range conflicts {
		prop.Conflicts = append(prop.Conflicts, "recorded")
	}
	if err := json.Unmarshal(sources, &prop.SourceRevisions); err != nil {
		prop.SourceRevisions = nil
	}
	s.considerAutoMergeMode(ctx, Prepared{PropID: proposalID, Decision: decision, Proposal: prop}, number, head, s.evaluationPassed(ctx, proposalID), noArm)
}

// evaluationPassed reports whether the release gate passed the proposal's
// tree before its pull request was reserved: the attempt's stored evaluation
// receipt names this proposal and its outcome is passed. A failed read, a
// missing receipt or one for another proposal is false.
func (s *Steps) evaluationPassed(ctx context.Context, proposalID string) bool {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return false
	}
	var passed bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM investigation_attempts a JOIN publication_receipts r
            ON (r.workspace_id,r.candidate_id)=(a.workspace_id,a.evaluation_receipt_id)
            WHERE a.workspace_id=$1 AND a.proposal_id=$2::uuid AND r.proposal_id=$2::uuid AND r.outcome='passed')`, s.Workspace, proposalID).Scan(&passed)
	})
	return err == nil && passed
}

// disarmAutoMerge turns GitHub auto-merge off on a pull request a reviewer
// rejected. It asks the forge with the kill-switch policy, which only ever
// disables, so asking for a pull request that is not armed changes nothing.
// A disarm, or a failure to disarm, is audited. A failure is also returned,
// joined with any audit failure, so the review check can fail and retry.
func (s *Steps) disarmAutoMerge(ctx context.Context, proposalID string, number int) error {
	if s == nil || number <= 0 {
		return nil
	}
	if !s.AutoMerge.Enabled && !s.mayBeArmed(ctx, proposalID) {
		return nil
	}
	merger, ok := s.Publisher.(nonSkillMerger)
	if !ok {
		return nil
	}
	res, err := merger.RequestNonSkillAutoMerge(ctx, publish.AutoMergeRequest{Policy: publish.AutoMergePolicy{Killed: true}, Number: number})
	switch {
	case err != nil:
		// Every failed try is audited, and the caller fails the check so the
		// next one tries again.
		auditErr := s.auditAutoMergeErr(ctx, proposalID, publish.AutoMergeResult{Action: "refused", Reason: "disarm-failed", Number: number})
		return errors.Join(err, auditErr)
	case res.Action != "disabled":
		return nil
	default:
		res.Reason = "review-declined"
	}
	s.auditAutoMerge(ctx, proposalID, res)
	return nil
}

// withdrawnOrQuarantined reads the persisted withdrawals and quarantines and
// returns a predicate over repository paths. A path is blocked when an active
// withdrawal names its knowledge URI, when an open quarantine lists it as
// invalid content, or when an open quarantine could not identify its invalid
// content. A failed read blocks every path.
func (s *Steps) withdrawnOrQuarantined(ctx context.Context) func(string) bool {
	if s == nil || s.DB == nil || s.Workspace == "" {
		return func(string) bool { return true }
	}
	var uris, quarantined []string
	denyAll := false
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT knowledge_uri FROM knowledge_withdrawals WHERE workspace_id=$1 AND active`, s.Workspace)
		if err != nil {
			return err
		}
		for rows.Next() {
			var uri string
			if err := rows.Scan(&uri); err != nil {
				rows.Close()
				return err
			}
			uris = append(uris, uri)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT coalesce(k, '') FROM release_quarantines q
			LEFT JOIN LATERAL jsonb_object_keys(q.invalid_digests) AS k ON true
			WHERE q.workspace_id=$1 AND q.cleared_at IS NULL`, s.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				return err
			}
			if p == "" {
				denyAll = true
			}
			quarantined = append(quarantined, p)
		}
		return rows.Err()
	})
	if err != nil {
		return func(string) bool { return true }
	}
	return func(p string) bool {
		if denyAll {
			return true
		}
		stem := strings.TrimSuffix(p, ".md")
		for _, uri := range uris {
			if uri == stem || strings.HasSuffix(uri, "/"+stem) {
				return true
			}
		}
		return slices.Contains(quarantined, p)
	}
}

// autoMergeArmed reports whether the curator enabled auto-merge for the
// proposal and has not disabled it since. It is read only when the opt-in is
// off, so that switching the opt-in off still disarms what was armed before.
// Callers that act on the answer use mayBeArmed, which fails safe.
func (s *Steps) autoMergeArmed(ctx context.Context, proposalID string) (bool, error) {
	if s.DB == nil || s.Workspace == "" || proposalID == "" {
		return false, nil
	}
	var armed bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT auto_merge_armed FROM proposals WHERE workspace_id=$1 AND id=$2`, s.Workspace, proposalID).Scan(&armed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read auto-merge state: %w", err)
	}
	return armed, nil
}

// mayBeArmed reports whether the proposal's pull request may have auto-merge
// enabled. A failed read counts as armed, so the caller still asks the forge
// to disarm it: the kill-switch request only ever disables, and disabling a
// pull request that is not armed changes nothing.
func (s *Steps) mayBeArmed(ctx context.Context, proposalID string) bool {
	armed, err := s.autoMergeArmed(ctx, proposalID)
	if err != nil {
		slog.WarnContext(ctx, "auto-merge state unreadable; treating as armed", "proposal", proposalID, "error_type", fmt.Sprintf("%T", err))
		return true
	}
	return armed
}

// auditAutoMerge records an auto-merge outcome. It is best effort: a failed
// write is logged and the caller goes on, as the forge already acted.
func (s *Steps) auditAutoMerge(ctx context.Context, proposalID string, res publish.AutoMergeResult) {
	if err := s.auditAutoMergeErr(ctx, proposalID, res); err != nil {
		slog.WarnContext(ctx, "auto-merge audit not written", "proposal", proposalID, "action", res.Action, "reason", res.Reason, "error_type", fmt.Sprintf("%T", err))
	}
}

// auditAutoMergeErr records an auto-merge outcome and the state it leaves the
// proposal in, in one transaction.
func (s *Steps) auditAutoMergeErr(ctx context.Context, proposalID string, res publish.AutoMergeResult) error {
	if s == nil || s.DB == nil || s.Workspace == "" {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if res.Action == "enabled" || res.Action == "disabled" {
			if _, err := tx.Exec(ctx, `UPDATE proposals SET auto_merge_armed=$3 WHERE workspace_id=$1 AND id=$2`,
				s.Workspace, proposalID, res.Action == "enabled"); err != nil {
				return err
			}
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{
			Actor: "curator", Action: "non-skill-auto-merge-" + res.Action, ObjectType: "proposal", ObjectID: proposalID,
			Details: map[string]any{"reason": res.Reason, "pr": res.Number, "files": res.Files, "bytes": res.Bytes},
		})
		return err
	})
}

// Audit actions that bar a proposal's pull request from auto-merge for good.
const (
	// auditDeclined records a reviewer's rejection, written before the
	// curator tries to disarm the pull request.
	auditDeclined = "proposal-declined"
	// auditEvaluationStale records that a pull request was adopted after
	// the base moved, so no gate evaluation covers it.
	auditEvaluationStale = "proposal-evaluation-stale"
)

// barAutoMerge records that the proposal's pull request may never be armed.
func (s *Steps) barAutoMerge(ctx context.Context, proposalID, action string) error {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "curator", Action: action, ObjectType: "proposal", ObjectID: proposalID})
		return err
	})
}

// requestDecline records a reviewer's rejection as soon as the review check
// sees it, before the forge is read, so a forge that stays unreachable cannot
// lose it. It is written once. The API records an attributed request itself
// (investigation.Store.RecordDecline) before it wakes the workflow, so this
// only covers a bare reject signal, which carries no actor. The proposal itself is marked rejected by
// declineProposal only after the forge shows it is not merged.
func (s *Steps) requestDecline(ctx context.Context, proposalID string) error {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2 AND action=$3)`,
			s.Workspace, proposalID, investigation.DeclineRequested).Scan(&seen); err != nil || seen {
			return err
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "reviewer", Action: investigation.DeclineRequested, ObjectType: "proposal", ObjectID: proposalID})
		return err
	})
}

// declineProposal persists a reviewer's rejection: the proposal is marked
// rejected and the audit log records it. It runs before the pull request is
// disarmed, so a disarm that keeps failing cannot lose the rejection. A
// merged proposal is left as it is.
func (s *Steps) declineProposal(ctx context.Context, proposalID string) error {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE proposals SET approval_status='rejected',updated_at=now()
            WHERE workspace_id=$1 AND id=$2 AND approval_status NOT IN ('merged','rejected')`, s.Workspace, proposalID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		actor, err := investigation.DeclineActor(ctx, tx, s.Workspace, proposalID)
		if err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: actor, Action: auditDeclined, ObjectType: "proposal", ObjectID: proposalID})
		return err
	})
}

// declineActor is who requested the proposal's rejection: the reviewer the
// API recorded, or "reviewer" when the pull request was closed on the forge.
func (s *Steps) declineActor(ctx context.Context, proposalID string) (string, error) {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return "reviewer", nil
	}
	actor := "reviewer"
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		actor, err = investigation.DeclineActor(ctx, tx, s.Workspace, proposalID)
		return err
	})
	return actor, err
}

// proposalDeclined reports whether a reviewer rejected the proposal, or
// requested its rejection before the forge could be read.
func (s *Steps) proposalDeclined(ctx context.Context, proposalID string) (bool, error) {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return false, nil
	}
	var declined bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM proposals WHERE workspace_id=$1 AND id=$2 AND approval_status='rejected')
            OR EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2::text AND action=$3)`,
			s.Workspace, proposalID, investigation.DeclineRequested).Scan(&declined)
	})
	return declined, err
}

// autoMergeBarred reports whether the proposal's pull request must never be
// armed: a reviewer declined it or requested that, or it was adopted without
// an evaluation.
// A failed read bars it.
func (s *Steps) autoMergeBarred(ctx context.Context, proposalID string) bool {
	if s == nil || s.DB == nil || s.Workspace == "" || proposalID == "" {
		return false
	}
	var barred bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM proposals WHERE workspace_id=$1 AND id=$2 AND approval_status='rejected')
            OR EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2::text AND action IN ($3,$4))`,
			s.Workspace, proposalID, auditEvaluationStale, investigation.DeclineRequested).Scan(&barred)
	})
	return err != nil || barred
}

// scanPullRequest rejects a pull request whose title, body or file contents
// match a secret rule. The error names the rule and never the matched value.
func scanPullRequest(title, body string, files map[string]string) error {
	findings := policy.ScanSecrets("title", title)
	findings = append(findings, policy.ScanSecrets("body", body)...)
	// Sorted, so the rule reported for a tree with several findings is
	// the same on every run.
	for _, path := range slices.Sorted(maps.Keys(files)) {
		findings = append(findings, policy.ScanSecrets("file", files[path])...)
	}
	if len(findings) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", publication.ErrRejected, findings[0].Rule)
}

func editDiff(prop curator.Proposal) string {
	var b strings.Builder
	for _, edit := range prop.Edits {
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n-%s\n+%s\n", edit.Path, edit.Path, edit.Old, edit.New)
	}
	return b.String()
}

// procedureReviewText is the fixed guidance a reviewer sees on a mined skill.
const procedureReviewText = "Reviewer: this skill was mined from repeated verified runs. Confirm each numbered step against the cited source span. " +
	"Confirm the access, expected-output, abort and safety sentences yourself: they are not machine-verified. " +
	"The run counts show observed correlation. They do not show that the steps cause the result, and nothing here has been executed or replayed."

// reviewNote returns the review notes of a mined skill: scope, support and
// counterexamples, from the stored decision. It carries no run, actor or trace
// data. It is empty for any other proposal. A failed read is returned, not
// treated as "no note": the pull request body is part of the request digest,
// so a body built without the note would differ from the one a retry builds.
func (t *attempt) reviewNote(ctx context.Context) (string, error) {
	s := t.steps
	if s.DB == nil || t.in.AttemptID == "" {
		return "", nil
	}
	var summary string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT summary FROM curator_decisions WHERE workspace_id=$1 AND attempt_id=$2 AND method='procedure'`,
			s.Workspace, t.in.AttemptID).Scan(&summary)
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && summary == "") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "Procedure review. " + summary + "\n\n" + procedureReviewText + "\n\n", nil
}

// prTitle is "Knowledge: " and the first claim, clipped on a character
// boundary to the forge's title limit. A title that fits is unchanged, so the
// request digest of an attempt opened earlier stays the same.
func prTitle(prop curator.Proposal) string {
	title := "Knowledge: " + prop.Claims[0].Claim
	if len(title) <= publish.MaxTitleBytes {
		return title
	}
	return clipUTF8(title, publish.MaxTitleBytes-3) + "..."
}

// clipUTF8 returns at most n bytes of s without splitting a character.
func clipUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

const diffTruncated = "\n[diff truncated: the pull request's changed files hold the full change]\n"

// prBodyWith builds the pull request body. A diff that would push the body
// past the forge's limit is cut with a note: the real change is the pull
// request's own diff. A body that fits is unchanged.
func prBodyWith(prop curator.Proposal, diff, note string) string {
	head := prBodyHead(prop, note)
	const open, closing = "\n```\n", "```\n"
	if room := publish.MaxBodyBytes - len(head) - len(open) - len(closing); len(diff) > room {
		diff = clipUTF8(diff, max(0, room-len(diffTruncated))) + diffTruncated
	}
	return clipUTF8(head+open+diff+closing, publish.MaxBodyBytes)
}

func prBodyHead(prop curator.Proposal, note string) string {
	var b strings.Builder
	b.WriteString("Curator proposal. A human must merge this. The curator cannot merge a skill, a script, or any change while non-skill auto-merge is off or a gate fails.\n")
	if !curator.SignOffRequired(prop) {
		b.WriteString("If this non-skill change auto-merges, revert it with a human pull request and then roll back publication if it was promoted. AKF_AUTO_MERGE_KILL=1 stops further auto-merge.\n")
	}
	b.WriteString("\n")
	b.WriteString(note)
	for _, claim := range prop.Claims {
		fmt.Fprintf(&b, "- %s (evidence: %s)\n", claim.Claim, strings.Join(claim.EvidenceIDs, ", "))
		for _, span := range claim.Spans {
			fmt.Fprintf(&b, "  - span %s bytes %d-%d lines %d-%d quote sha256 %s\n", span.EvidenceID, span.StartByte, span.EndByte,
				span.StartLine, span.EndLine, span.QuoteSHA256[:min(12, len(span.QuoteSHA256))])
		}
	}
	if acks := curator.AckSentences(prop.Claims); len(acks) > 0 {
		b.WriteString("\nThe reviewer must confirm these sentences. They are not machine-verified:\n")
		for _, sentence := range acks {
			fmt.Fprintf(&b, "- [ ] %s\n", sentence)
		}
	}
	return b.String()
}

// proposalCorpus is the attempt's pinned base tree.
func (t *attempt) proposalCorpus(ctx context.Context) (string, map[string]string, error) {
	if t.loadCorpus == nil {
		return "", nil, errNoAttempt
	}
	return t.loadCorpus(ctx)
}

// errProposalDoesNotApply marks a proposal whose edits cannot be applied to
// its pinned tree. The tree and the proposal are fixed, so a retry fails the
// same way.
var errProposalDoesNotApply = errors.New("proposal does not apply to its pinned tree")

// proposalEdits applies the edits to the pinned tree. Every hunk is located
// in the pinned file, where the grounding check validated it, and the hunks
// of one file are spliced from the end, so one hunk's new text can never move
// or capture another hunk.
func proposalEdits(prepared Prepared) (map[string]string, string, error) {
	type hunk struct {
		start, end int
		text       string
	}
	files := map[string]string{}
	hunks := map[string][]hunk{}
	var order []string
	var diff strings.Builder
	for _, edit := range prepared.Proposal.Edits {
		body, ok := prepared.Files[edit.Path]
		if edit.Old == "" && !ok {
			if _, dup := files[edit.Path]; dup {
				return nil, "", fmt.Errorf("%w: %s is created twice", errProposalDoesNotApply, edit.Path)
			}
			files[edit.Path] = edit.New
			fmt.Fprintf(&diff, "--- /dev/null\n+++ b/%s\n+%s\n", edit.Path, edit.New)
			continue
		}
		if !ok {
			return nil, "", fmt.Errorf("%w: missing %s", errProposalDoesNotApply, edit.Path)
		}
		start := strings.Index(body, edit.Old)
		if edit.Old == "" || start < 0 || strings.Count(body, edit.Old) != 1 {
			return nil, "", fmt.Errorf("%w: hunk does not match exactly one place in %s", errProposalDoesNotApply, edit.Path)
		}
		if _, seen := hunks[edit.Path]; !seen {
			order = append(order, edit.Path)
		}
		hunks[edit.Path] = append(hunks[edit.Path], hunk{start: start, end: start + len(edit.Old), text: edit.New})
		fmt.Fprintf(&diff, "--- a/%s\n+++ b/%s\n-%s\n+%s\n", edit.Path, edit.Path, edit.Old, edit.New)
	}
	for _, path := range order {
		list := hunks[path]
		slices.SortFunc(list, func(a, b hunk) int { return cmp.Compare(b.start, a.start) })
		body := prepared.Files[path]
		next := len(body)
		for _, h := range list {
			if h.end > next {
				return nil, "", fmt.Errorf("%w: hunks overlap in %s", errProposalDoesNotApply, path)
			}
			body = body[:h.start] + h.text + body[h.end:]
			next = h.start
		}
		files[path] = body
	}
	return files, diff.String(), nil
}
