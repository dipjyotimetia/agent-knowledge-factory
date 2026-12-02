// Package workflows turns a gap into a pull request and publishes only after
// a verified merge commit. The sync runner and the Temporal workflow call the
// same steps.
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SignalReview is the durable signal sent by a verified webhook.
const SignalReview = "review"

// ReviewSignal is what a human did. The alias keeps Temporal payloads identical
// to the historical workflow type.
type ReviewSignal = domain.ReviewSignal

// Steps are the side effects of curation.
type Steps struct {
	Workspace     string
	KnowledgeRoot string
	Gaps          *gaps.Service
	DB            interface {
		WithWorkspace(ctx context.Context, workspaceID string, fn func(context.Context, pgx.Tx) error) error
	}
	Index            *index.Service
	Publication      *publication.Service
	Publisher        publish.Publisher
	Evidence         []curator.Evidence
	Rules            []curator.Rule
	Advisor          curator.Modeler
	MaxModelCalls    int
	MaxSourceFetches int
	MaxTokens        int
	CasesPath        string
	// DataAccess is the contract policy (KF-32). The zero value is the default.
	DataAccess    dataaccess.Policy
	FetchEvidence EvidenceLoader
	// KnowledgeScan is the KF-33 claim, conflict and review scan of the active
	// release. Nil skips it.
	KnowledgeScan func(context.Context) error
	// Agentic, when set on an investigation attempt, replaces the direct
	// call to the deterministic curator with the bounded investigation.
	Agentic *Agentic
	// Procedures identifies gaps made from mined procedures (KF-30), so their
	// skills get the extra validation. Nil applies it to tagged skills only.
	Procedures ProcedureSource
	// AutoMerge is the workspace opt-in for non-skill memory. The zero value is
	// off. Skills and scripts never use it.
	AutoMerge publish.AutoMergePolicy
	// Feedback is the KF-29 store. Nil keeps feedback out of curation entirely:
	// nothing is offered, linked or captured.
	Feedback *feedback.Store
	// ReviewAttribution returns a verified forge identity for a human change in
	// a merged pull request. Nil labels every human change unknown.
	ReviewAttribution func(path, stage string) (actor string, ok bool)
	attemptIn         investigation.Input
	attemptID         string
	loadCorpus        func(context.Context) (string, map[string]string, error)
	attemptFeedback   func(context.Context) ([]string, error)
	// attemptFeedbackIDs lists the feedback the attempt was offered.
	attemptFeedbackIDs func(context.Context) ([]string, error)
	// offeredFeedback and citedFeedback are what this Prepare call offered and
	// what the decision used as leads. They are linked with the proposal.
	offeredFeedback []string
	citedFeedback   []string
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
	Branch   string
}

// Opened is a pull request waiting for a human.
type Opened struct {
	Prepared
	Number  int
	URL     string
	HeadSHA string
	Branch  string
}

// Published is the result of the merge check.
type Published struct {
	Published bool
	Revision  string
	State     string
}

// Prepare gathers evidence, proposes, and moves the gap. It does not open a PR
// unless the decision is update; the caller does that in Open.
func (s *Steps) Prepare(ctx context.Context, gapID string) (Prepared, error) {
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
		return s.loadPrepared(ctx, gap)
	}
	if s.MaxSourceFetches > 0 && len(s.Evidence) > s.MaxSourceFetches {
		return Prepared{}, fmt.Errorf("source fetch budget exceeded")
	}
	base, files, err := s.proposalCorpus(ctx)
	if err != nil {
		return Prepared{}, err
	}
	var observations []string
	if s.attemptFeedback != nil {
		observations, err = s.attemptFeedback(ctx)
		if err != nil {
			return Prepared{}, err
		}
		if s.attemptFeedbackIDs != nil {
			if s.offeredFeedback, err = s.attemptFeedbackIDs(ctx); err != nil {
				return Prepared{}, err
			}
		}
	} else if s.Feedback != nil && s.Feedback.DB != nil {
		observations, err = s.relevantFeedback(ctx, gap)
		if err != nil {
			return Prepared{}, err
		}
	}
	var suggested *curator.Edit
	if gap.Report.Suggested != nil {
		suggested = &curator.Edit{Path: gap.Report.Suggested.Path, Old: gap.Report.Suggested.Old, New: gap.Report.Suggested.New}
	}
	if s.Agentic != nil && s.attemptID != "" {
		decision, err := s.investigate(ctx, gap, base, files)
		if err != nil {
			return Prepared{}, err
		}
		s.citedFeedback = citedFeedback(decision, s.offeredFeedback)
		return s.finishPrepare(ctx, gapID, base, files, decision.Proposal())
	}
	prop, err := curator.Propose(ctx, curator.Request{
		GapID:         gapID,
		Category:      gap.Report.Category,
		Summary:       gap.Report.Summary,
		Observed:      gap.Report.Observed,
		Expected:      gap.Report.Expected,
		Suggested:     suggested,
		Feedback:      observations,
		Files:         files,
		Evidence:      s.Evidence,
		Rules:         s.Rules,
		Advisor:       s.Advisor,
		MaxModelCalls: s.MaxModelCalls,
		MaxTokens:     s.MaxTokens,
		DataAccess:    &curator.DataAccessGate{Policy: s.DataAccess},
	})
	if err != nil {
		return Prepared{}, err
	}
	s.citedFeedback = s.offeredFeedback
	return s.finishPrepare(ctx, gapID, base, files, prop)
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

// relevantFeedback is the legacy (non-attempt) selection. It uses the same
// scoped query as an attempt: the gap's own knowledge refs and run at the
// published release, never every unread observation in the workspace.
func (s *Steps) relevantFeedback(ctx context.Context, gap domain.Gap) ([]string, error) {
	release, err := s.Feedback.PublishedRelease(ctx, s.Workspace)
	if err != nil {
		return nil, err
	}
	var runs []string
	if gap.Report.AgentRunID != "" {
		runs = []string{gap.Report.AgentRunID}
	}
	picked, err := s.Feedback.ListRelevantFeedback(ctx, s.Workspace, "", feedback.Workspace(s.Workspace), gap.Report.KnowledgeRefs, runs, release)
	if err != nil {
		return nil, err
	}
	var out []string
	s.offeredFeedback = nil
	for _, f := range picked {
		out = append(out, f.Observation)
		s.offeredFeedback = append(s.offeredFeedback, f.ID)
	}
	return out, nil
}

// finishPrepare moves the gap and stores the proposal for any curator result.
func (s *Steps) finishPrepare(ctx context.Context, gapID, base string, files map[string]string, prop curator.Proposal) (Prepared, error) {
	gap, err := s.Gaps.Status(ctx, s.Workspace, gapID)
	if err != nil {
		return Prepared{}, err
	}
	prop = curator.Screen(files, prop, 0)
	if prop.Decision == curator.DecisionRetire {
		if err := curator.Validate(curator.Request{Files: files}, prop); err != nil {
			prop = curator.Proposal{Decision: curator.DecisionInsufficient, Conflicts: []string{"retire-rejected"}}
		}
	}
	prepared := Prepared{GapID: gapID, Decision: prop.Decision, Proposal: prop, Files: files, BaseSHA: base}
	if prop.Decision != "update" && prop.Decision != "create-skill" && prop.Decision != curator.DecisionRetire {
		reason := prop.Decision
		if len(prop.Conflicts) > 0 {
			reason = strings.Join(prop.Conflicts, "; ")
		}
		next, err := s.Gaps.Transition(ctx, s.Workspace, gapID, domain.StateInsufficientEvidence, "curator", reason)
		if err != nil {
			return Prepared{}, err
		}
		prepared.State = next.State
		return prepared, nil
	}
	prepared.PropID = s.attemptID
	if prepared.PropID == "" {
		prepared.PropID = proposalID(s.Workspace, gapID)
	}
	if s.attemptID == "" {
		if err := s.persistEvidence(ctx, gap, prepared.Proposal); err != nil {
			return Prepared{}, err
		}
	}
	if err := s.upsertProposal(ctx, prepared); err != nil {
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

// Open creates the pull request and waits for review. It does not merge.
func (s *Steps) Open(ctx context.Context, prepared Prepared) (Opened, error) {
	if !actionable(prepared.Decision) {
		return Opened{Prepared: prepared}, nil
	}
	if prepared.PropID == "" {
		return Opened{}, fmt.Errorf("refusing to open a pull request without a persisted proposal")
	}
	if existing, ok, err := s.loadOpened(ctx, prepared); err != nil {
		return Opened{}, err
	} else if ok {
		return existing, nil
	}
	files, diff, err := proposalEdits(prepared)
	if err != nil {
		return Opened{}, err
	}
	expectedBase := prepared.BaseSHA
	if expectedBase == "" {
		// A filesystem corpus has no commit SHA. Pin the request to the forge
		// head instead of the removed unpinned contents API. No head is an error.
		if s.Publisher == nil {
			return Opened{}, errors.New("pinned base required")
		}
		head, err := s.Publisher.DefaultHead(ctx)
		if err != nil || head == "" {
			return Opened{}, errors.New("pinned base required")
		}
		expectedBase = head
	}
	title := "Knowledge: " + prepared.Proposal.Claims[0].Claim
	body := prBodyWith(prepared.Proposal, diff, s.reviewNote(ctx))
	if err := scanPullRequest(title, body, files); err != nil {
		return Opened{}, err
	}

	var treeDigest string
	var gateErr error
	if s.Publication != nil {
		full := maps.Clone(prepared.Files)
		maps.Copy(full, files)
		if err := s.Publication.PinProposal(ctx, prepared.PropID, prepared.BaseSHA); err != nil {
			return Opened{}, err
		}
		receipt, err := s.Publication.EvaluateCandidate(ctx, prepared.PropID, prepared.BaseSHA, full)
		treeDigest, gateErr = receipt.TreeDigest, err
	} else {
		gateErr = s.vetProposal(ctx, prepared, files)
	}
	if err := gateErr; err != nil {
		if errors.Is(err, ErrCriticalRegression) {
			_, _ = s.Gaps.Transition(ctx, s.Workspace, prepared.GapID, domain.StateFailed, "evaluator", err.Error())
		}
		return Opened{}, err
	}
	branch := prepared.Branch
	if branch == "" {
		branch = "curator/" + prepared.GapID
	}
	result, err := s.Publisher.CreatePullRequest(ctx, publish.Request{
		ExpectedBase: expectedBase, TreeDigest: treeDigest,
		Title:  title,
		Body:   body,
		Branch: branch,
		Files:  files,
	})
	if err != nil {
		return Opened{}, err
	}
	if s.Publication != nil {
		err = s.Publication.RecordMapping(ctx, prepared.PropID, prepared.BaseSHA, result)
	} else {
		err = s.recordPullRequest(ctx, prepared.PropID, result)
	}
	if err != nil {
		return Opened{}, err
	}
	s.considerAutoMerge(ctx, prepared, result.Number, result.HeadSHA, s.Publication != nil)
	current, err := s.Gaps.Status(ctx, s.Workspace, prepared.GapID)
	if err != nil {
		return Opened{}, err
	}
	if domain.CanTransition(current.State, domain.StateAwaitingReview) {
		if _, err := s.Gaps.Transition(ctx, s.Workspace, prepared.GapID, domain.StateAwaitingReview, "curator", result.URL); err != nil {
			return Opened{}, err
		}
	}
	opened := Opened{Prepared: prepared, Number: result.Number, URL: result.URL, HeadSHA: result.HeadSHA, Branch: branch}
	opened.Files = files
	return opened, nil
}

// Publish reindexes only when the default branch head is the claimed merge SHA.
func (s *Steps) Publish(ctx context.Context, opened Opened, signal ReviewSignal) (Published, error) {
	current, err := s.Gaps.Status(ctx, s.Workspace, opened.GapID)
	if err != nil {
		return Published{}, err
	}
	if current.State == domain.StatePublished || current.State == domain.StateVerified {
		return Published{Published: true, Revision: signal.MergeSHA, State: current.State}, nil
	}
	if signal.Rejected || !signal.Merged {
		reason := signal.Reason
		if reason == "" {
			reason = "review rejected"
		}
		next, err := s.Gaps.Transition(ctx, s.Workspace, opened.GapID, domain.StateRejected, "reviewer", reason)
		if err != nil {
			return Published{}, err
		}
		// A rejected proposal consumes no feedback. It stays available, and it
		// cannot produce another proposal without new authoritative evidence.
		if err := s.disposeFeedback(ctx, opened.PropID, feedback.DispositionRejected); err != nil {
			return Published{}, err
		}
		return Published{State: next.State}, nil
	}
	if s.Publication != nil {
		if err := s.captureMerged(ctx, opened, signal); err != nil {
			return Published{}, err
		}
		_, err := s.Publication.RequestRelease(ctx, publication.Request{Trigger: "pr-merge", GapID: opened.GapID, PRNumber: opened.Number})
		return Published{State: current.State}, err
	}
	head, err := s.Publisher.DefaultHead(ctx)
	if err != nil {
		return Published{}, err
	}
	if head == "" || head != signal.MergeSHA {
		return Published{}, publish.ErrNotMerged
	}
	merged, err := s.Publisher.Tree(ctx, signal.MergeSHA)
	if err != nil {
		return Published{}, err
	}
	root, err := materialize(s.KnowledgeRoot, merged)
	if err != nil {
		return Published{}, err
	}
	defer os.RemoveAll(root)
	if _, err := s.Gaps.Status(ctx, s.Workspace, opened.GapID); err != nil {
		return Published{}, err
	}
	// A gap is verified only through explicit case links an operator recorded.
	// Nothing is inferred from the words of the gap or of a case answer (KF-35).
	var targeted []string
	executionClaim := false
	if s.CasesPath != "" {
		if _, err := evaluations.Load(s.CasesPath); err != nil {
			return Published{}, err
		}
		targeted, executionClaim, err = s.explicitTargets(ctx, opened.GapID)
		if err != nil {
			return Published{}, err
		}
	}
	if err := s.captureMerged(ctx, opened, signal); err != nil {
		return Published{}, err
	}
	before, after, err := s.commitCandidate(ctx, signal.MergeSHA, root, opened.PropID)
	if err != nil {
		if errors.Is(err, ErrCriticalRegression) {
			_, _ = s.Gaps.Transition(ctx, s.Workspace, opened.GapID, domain.StateFailed, "evaluator", err.Error())
		}
		return Published{}, err
	}
	current, err = s.Gaps.Status(ctx, s.Workspace, opened.GapID)
	if err != nil {
		return Published{}, err
	}
	if domain.CanTransition(current.State, domain.StateAccepted) {
		if _, err := s.Gaps.Transition(ctx, s.Workspace, opened.GapID, domain.StateAccepted, "reviewer", "merge commit verified"); err != nil {
			return Published{}, err
		}
		current.State = domain.StateAccepted
	}
	if !domain.CanTransition(current.State, domain.StatePublished) {
		return Published{Published: true, Revision: signal.MergeSHA, State: current.State}, nil
	}
	next, err := s.Gaps.Transition(ctx, s.Workspace, opened.GapID, domain.StatePublished, "publisher", signal.MergeSHA)
	if err != nil {
		return Published{}, err
	}
	// A gap that claims an execution improvement is not verified by retrieval
	// proof. This path has no replay, so it stays published.
	if s.CasesPath != "" && !executionClaim && evaluations.ProvesImprovement(before, after, targeted) && domain.CanTransition(next.State, domain.StateVerified) {
		verified, err := s.Gaps.Transition(ctx, s.Workspace, opened.GapID, domain.StateVerified, "evaluator", "targeted case improved")
		if err != nil {
			return Published{}, err
		}
		next = verified
	}
	return Published{Published: true, Revision: signal.MergeSHA, State: next.State}, nil
}

// captureMerged records the semantic diff of human edits of a merged proposal
// once the default branch head is the claimed merge commit, then marks the
// proposal's cited feedback merged. It writes nothing for an unverified merge.
func (s *Steps) captureMerged(ctx context.Context, opened Opened, signal ReviewSignal) error {
	if s.Feedback == nil || s.Feedback.DB == nil || s.Publisher == nil || signal.MergeSHA == "" {
		return nil
	}
	head, err := s.Publisher.DefaultHead(ctx)
	if err != nil {
		return err
	}
	if head != signal.MergeSHA {
		return nil
	}
	var base map[string]string
	if opened.BaseSHA != "" {
		base, err = s.Publisher.Tree(ctx, opened.BaseSHA)
	} else {
		// A local fixture run has no pinned base commit. The edits are applied
		// to the local corpus and only the edited paths are compared.
		_, base, err = s.proposalCorpus(ctx)
	}
	if err != nil {
		return err
	}
	edits, _, err := proposalEdits(Prepared{Proposal: opened.Proposal, Files: base})
	if err != nil {
		return err
	}
	headSHA := signal.HeadSHA
	if headSHA == "" {
		headSHA = opened.HeadSHA
		// The signal does not always carry the head. The forge knows the pull
		// request's final head, which is what the reviewer approved.
		if forge, ok := s.Publisher.(interface {
			PullRequest(context.Context, int) (publish.PullRequest, error)
		}); ok && opened.Number > 0 {
			if pr, err := forge.PullRequest(ctx, opened.Number); err == nil && pr.HeadSHA != "" {
				headSHA = pr.HeadSHA
			}
		}
	}
	if _, err := captureReview(ctx, s.Feedback, s.Publisher, s.Workspace, opened.PropID, edits,
		reviewedPR{Number: opened.Number, BaseSHA: opened.BaseSHA, HeadSHA: headSHA, MergeSHA: signal.MergeSHA}, s.ReviewAttribution); err != nil {
		return err
	}
	return s.disposeFeedback(ctx, opened.PropID, feedback.DispositionMerged)
}

func (s *Steps) disposeFeedback(ctx context.Context, proposalID string, to feedback.Disposition) error {
	if s.Feedback == nil || s.Feedback.DB == nil || proposalID == "" {
		return nil
	}
	_, err := s.Feedback.Dispose(ctx, s.Workspace, proposalID, to)
	return err
}

func (s *Steps) upsertProposal(ctx context.Context, prepared Prepared) error {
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
				claim_evidence_map, conflicts, risk_level, approval_status, decision, model_name,
				input_tokens, output_tokens
			) VALUES (
				$1, $2, ARRAY[$3]::uuid[], $4, $5, $6, $7, $8, $9, $10, 'draft', $11, $12, $13, $14
			)
			ON CONFLICT (id) DO UPDATE SET
				edits = EXCLUDED.edits,
				claim_evidence_map = EXCLUDED.claim_evidence_map,
				target_paths = EXCLUDED.target_paths,
				source_revisions = EXCLUDED.source_revisions,
				diff = EXCLUDED.diff,
				conflicts = EXCLUDED.conflicts,
				decision = EXCLUDED.decision,
				model_name = EXCLUDED.model_name,
				input_tokens = EXCLUDED.input_tokens,
				output_tokens = EXCLUDED.output_tokens,
				updated_at = now()
		`, prepared.PropID, s.Workspace, prepared.GapID, revisions, paths, diff, edits, claims, conflicts,
			prepared.Proposal.Risk, prepared.Decision, prepared.Proposal.Model, prepared.Proposal.InputTokens, prepared.Proposal.OutputTokens)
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
			ProposalID: prepared.PropID, AttemptID: s.attemptID, GapID: prepared.GapID,
			Offered: s.offeredFeedback, Cited: s.citedFeedback, AffectedPaths: paths,
			EvidenceDigests: authoritativeDigests(s.Evidence), SourceDigests: sourceDigests(prepared.Proposal),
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

func (s *Steps) loadPrepared(ctx context.Context, gap domain.Gap) (Prepared, error) {
	base, files, err := s.proposalCorpus(ctx)
	if err != nil {
		return Prepared{}, err
	}
	if s.DB == nil {
		return Prepared{}, fmt.Errorf("proposal for %s is not stored", gap.ID)
	}
	var prop curator.Proposal
	var propID string
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var edits, claims []byte
		scanErr := tx.QueryRow(ctx, `
			SELECT id, decision, edits, claim_evidence_map
			FROM proposals
			WHERE $1 = ANY(gap_ids) AND ($2='' OR id::text=$2)
			ORDER BY created_at DESC
			LIMIT 1
		`, gap.ID, s.attemptID).Scan(&propID, &prop.Decision, &edits, &claims)
		if scanErr != nil {
			return scanErr
		}
		if err := json.Unmarshal(edits, &prop.Edits); err != nil {
			return err
		}
		return json.Unmarshal(claims, &prop.Claims)
	})
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{GapID: gap.ID, Decision: prop.Decision, State: gap.State, Proposal: prop, Files: files, PropID: propID, BaseSHA: base}, nil
}

func (s *Steps) loadOpened(ctx context.Context, prepared Prepared) (Opened, bool, error) {
	if s.DB == nil || prepared.PropID == "" {
		return Opened{}, false, nil
	}
	var url, branch, head string
	var number int
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT coalesce(git_pr_url, ''), coalesce(git_branch, ''), coalesce(head_sha, ''), coalesce(git_pr_number, 0)
			FROM proposals WHERE id = $1
		`, prepared.PropID).Scan(&url, &branch, &head, &number)
	})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && url == "") {
		return Opened{}, false, nil
	}
	if err != nil {
		return Opened{}, false, err
	}
	return Opened{Prepared: prepared, Number: number, URL: url, HeadSHA: head, Branch: branch}, true, nil
}

func (s *Steps) recordPullRequest(ctx context.Context, proposalID string, result publish.Result) error {
	if s.DB == nil || proposalID == "" {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE proposals
			SET git_pr_url = $2, git_branch = $3, head_sha = $4, git_pr_number = $5, approval_status = 'open', updated_at = now()
			WHERE id = $1
		`, proposalID, result.URL, result.Branch, result.HeadSHA, result.Number)
		return err
	})
}

func actionable(decision string) bool {
	return decision == "update" || decision == "create-skill" || decision == curator.DecisionRetire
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
	if s == nil || number <= 0 {
		return
	}
	if !s.AutoMerge.Enabled && !s.autoMergeArmed(ctx, prepared.PropID) {
		return
	}
	merger, ok := s.Publisher.(nonSkillMerger)
	if !ok {
		s.auditAutoMerge(ctx, prepared.PropID, publish.AutoMergeResult{Action: "refused", Reason: "forge", Number: number})
		return
	}
	evidence := prepared.Decision == curator.DecisionRetire
	for _, src := range prepared.Proposal.SourceRevisions {
		if src.Digest != "" && src.Location != "" && src.Revision != "" {
			evidence = true
		}
	}
	if prepared.Decision == curator.DecisionUpdate && len(prepared.Proposal.SourceRevisions) == 0 {
		evidence = false
	}
	res, err := merger.RequestNonSkillAutoMerge(ctx, publish.AutoMergeRequest{
		Policy: s.AutoMerge, Number: number, HeadSHA: head, Decision: prepared.Decision,
		EvalPassed: evalPassed, EvidencePinned: evidence, Contradictions: len(prepared.Proposal.Conflicts),
	})
	if err != nil {
		res = publish.AutoMergeResult{Action: "refused", Reason: "forge", Number: number}
	}
	s.auditAutoMerge(ctx, prepared.PropID, res)
}

// considerStoredAutoMerge retries the non-skill gate for a pull request that
// was opened before its checks were green. It reads the stored decision.
func (s *Steps) considerStoredAutoMerge(ctx context.Context, proposalID string, number int, head string) {
	if s == nil || s.DB == nil || proposalID == "" {
		return
	}
	var decision string
	var conflicts, sources int
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT decision, coalesce(jsonb_array_length(conflicts), 0), coalesce(jsonb_array_length(source_revisions), 0)
			FROM proposals WHERE workspace_id=$1 AND id=$2`, s.Workspace, proposalID).Scan(&decision, &conflicts, &sources)
	})
	if err != nil {
		return
	}
	prop := curator.Proposal{Decision: decision}
	for range conflicts {
		prop.Conflicts = append(prop.Conflicts, "recorded")
	}
	for range sources {
		prop.SourceRevisions = append(prop.SourceRevisions, curator.Source{Location: "stored", Revision: strings.Repeat("a", 40), Digest: "sha256"})
	}
	s.considerAutoMerge(ctx, Prepared{PropID: proposalID, Decision: decision, Proposal: prop}, number, head, s.Publication != nil)
}

// autoMergeArmed reports whether the audit log shows auto-merge enabled for
// the proposal and not disabled since. It is read only when the opt-in is off.
func (s *Steps) autoMergeArmed(ctx context.Context, proposalID string) bool {
	if s.DB == nil || s.Workspace == "" || proposalID == "" {
		return false
	}
	var armed bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce((SELECT action='non-skill-auto-merge-enabled' FROM audit_events
			WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2
			AND action IN ('non-skill-auto-merge-enabled','non-skill-auto-merge-disabled')
			ORDER BY created_at DESC, id DESC LIMIT 1), false)`, s.Workspace, proposalID).Scan(&armed)
	})
	return err == nil && armed
}

func (s *Steps) auditAutoMerge(ctx context.Context, proposalID string, res publish.AutoMergeResult) {
	if s == nil || s.DB == nil || s.Workspace == "" {
		return
	}
	_ = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{
			Actor: "curator", Action: "non-skill-auto-merge-" + res.Action, ObjectType: "proposal", ObjectID: proposalID,
			Details: map[string]any{"reason": res.Reason, "pr": res.Number, "files": res.Files, "bytes": res.Bytes},
		})
		return err
	})
}

// scanPullRequest rejects a pull request whose title, body or file contents
// match a secret rule. The error names the rule and never the matched value.
func scanPullRequest(title, body string, files map[string]string) error {
	findings := policy.ScanSecrets("title", title)
	findings = append(findings, policy.ScanSecrets("body", body)...)
	for _, contents := range files {
		findings = append(findings, policy.ScanSecrets("file", contents)...)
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

func proposalID(workspace, gapID string) string {
	return uuid.NewSHA1(uuid.MustParse("6ba7b811-9dad-11d1-80b4-00c04fd430c8"), []byte(workspace+"/"+gapID)).String()
}

// procedureReviewText is the fixed guidance a reviewer sees on a mined skill.
const procedureReviewText = "Reviewer: this skill was mined from repeated verified runs. Confirm each numbered step against the cited source span. " +
	"Confirm the access, expected-output, abort and safety sentences yourself: they are not machine-verified. " +
	"The run counts show observed correlation. They do not show that the steps cause the result, and nothing here has been executed or replayed."

// reviewNote returns the review notes of a mined skill: scope, support and
// counterexamples, from the stored decision. It carries no run, actor or trace
// data. It is empty for any other proposal.
func (s *Steps) reviewNote(ctx context.Context) string {
	if s.DB == nil || s.attemptID == "" {
		return ""
	}
	var summary string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT summary FROM curator_decisions WHERE workspace_id=$1 AND attempt_id=$2 AND method='procedure'`,
			s.Workspace, s.attemptID).Scan(&summary)
	})
	if err != nil || summary == "" {
		return ""
	}
	return "Procedure review. " + summary + "\n\n" + procedureReviewText + "\n\n"
}

func prBodyWith(prop curator.Proposal, diff, note string) string {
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
	b.WriteString("\n```\n")
	b.WriteString(diff)
	b.WriteString("```\n")
	return b.String()
}

func readTree(root string) (map[string]string, error) {
	base, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	var rels []string
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel, err = safeRel(rel)
		if err != nil {
			return err
		}
		rels = append(rels, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, rel := range rels {
		body, err := readRoot(base, rel)
		if err != nil {
			return nil, err
		}
		out[rel] = string(body)
	}
	return out, nil
}

func materialize(root string, overlays map[string]string) (string, error) {
	files, err := readTree(root)
	if err != nil {
		return "", err
	}
	for rel, body := range overlays {
		rel, err = safeRel(rel)
		if err != nil {
			return "", err
		}
		files[rel] = body
	}
	dest, err := os.MkdirTemp("", "akf-publish-")
	if err != nil {
		return "", err
	}
	tree, err := os.OpenRoot(dest)
	if err != nil {
		return "", err
	}
	defer tree.Close()
	for rel, body := range files {
		if dir := path.Dir(rel); dir != "." {
			if err := tree.MkdirAll(dir, 0o750); err != nil {
				return "", err
			}
		}
		if err := tree.WriteFile(rel, []byte(body), 0o600); err != nil {
			return "", err
		}
	}
	return dest, nil
}

func readRoot(base *os.Root, rel string) ([]byte, error) {
	file, err := base.Open(rel)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, 8<<20))
}

func safeRel(rel string) (string, error) {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("refusing path %q", rel)
	}
	return rel, nil
}

func (s *Steps) proposalCorpus(ctx context.Context) (string, map[string]string, error) {
	if s.loadCorpus != nil {
		return s.loadCorpus(ctx)
	}
	if s.Publication != nil {
		base, files, err := s.Publication.ProposalBase(ctx)
		return base.SHA, files, err
	}
	files, err := readTree(s.KnowledgeRoot)
	return "", files, err
}

func proposalEdits(prepared Prepared) (map[string]string, string, error) {
	files := map[string]string{}
	var diff strings.Builder
	for _, edit := range prepared.Proposal.Edits {
		body, ok := prepared.Files[edit.Path]
		if previous, exists := files[edit.Path]; exists {
			body, ok = previous, true
		}
		if edit.Old == "" && !ok {
			files[edit.Path] = edit.New
			fmt.Fprintf(&diff, "--- /dev/null\n+++ b/%s\n+%s\n", edit.Path, edit.New)
			continue
		}
		if !ok {
			return nil, "", fmt.Errorf("missing %s", edit.Path)
		}
		files[edit.Path] = strings.Replace(body, edit.Old, edit.New, 1)
		fmt.Fprintf(&diff, "--- a/%s\n+++ b/%s\n-%s\n+%s\n", edit.Path, edit.Path, edit.Old, edit.New)
	}
	return files, diff.String(), nil
}

// explicitTargets returns the retrieval cases explicitly linked to a gap, and
// whether the gap also has an execution link, which retrieval proof cannot
// satisfy.
func (s *Steps) explicitTargets(ctx context.Context, gapID string) ([]string, bool, error) {
	if s.DB == nil {
		return nil, false, nil
	}
	var ids []string
	var execution bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT case_id FROM gap_retrieval_cases WHERE workspace_id=$1 AND gap_id=$2::uuid ORDER BY case_id`, s.Workspace, gapID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM gap_evaluation_links WHERE workspace_id=$1 AND gap_id=$2::uuid)`, s.Workspace, gapID).Scan(&execution)
	})
	return ids, execution, err
}
