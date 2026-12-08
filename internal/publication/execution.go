package publication

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/jackc/pgx/v5"
)

// ExecutionGate configures the KF-35 execution replay gate. The zero value is
// off, and a service with it off behaves exactly as before: retrieval proof
// stays retrieval proof and no replay runs. When Enabled, a candidate is
// replayed against the pinned baseline with the same runner, configuration and
// ranking, and the release is rejected unless the replay passes. A dataset that
// is missing, malformed, drifted or too small is a rejection, never a skipped
// check.
type ExecutionGate struct {
	Enabled bool
	// DatasetPath is the operator's execution dataset.
	DatasetPath string
	// Runner defaults to the deterministic fixture runner. A live runner needs an
	// explicit Policy and Repetitions: a gate on a stochastic provider without a
	// stated threshold is refused.
	Runner replay.Runner
	Policy replay.GatePolicy
	// Repetitions are the paired repetitions. Zero means one for the fixture
	// runner.
	Repetitions int
	SeedPolicy  string
	// RequireProof makes execution proof the only way a gap becomes verified:
	// a gap with no explicit execution link stays published. Without it, a gap
	// with no execution link keeps its retrieval proof, and a gap with a link is
	// verified by execution proof only.
	RequireProof bool
}

func (g ExecutionGate) runner() replay.Runner {
	if g.Runner == nil {
		return replay.FixtureRunner{}
	}
	return g.Runner
}

// settings returns the policy and repetitions the gate runs with, or an error
// when a live runner is not explicitly configured.
func (g ExecutionGate) settings() (replay.GatePolicy, int, error) {
	id := g.runner().Identity()
	policy, reps := g.Policy, g.Repetitions
	if !id.Live {
		if policy.PassThreshold == 0 {
			policy = replay.DeterministicPolicy
		}
		if reps == 0 {
			reps = 1
		}
	}
	if id.Live && (g.Policy.PassThreshold == 0 || g.Repetitions == 0) {
		return policy, reps, errors.New("a live runner needs an explicit pass threshold and repetitions")
	}
	if err := policy.Valid(); err != nil {
		return policy, reps, err
	}
	if reps < 1 || reps > replay.MaxRepetitions {
		return policy, reps, errors.New("repetitions out of range")
	}
	return policy, reps, nil
}

// replayStore is the persistence of replay for this workspace.
func (s *Service) replayStore() replay.Store {
	return replay.Store{DB: s.DB, Workspace: s.Workspace}
}

// executionDataset loads the gate dataset and requires the gate minimums.
func (s *Service) executionDataset() (replay.Dataset, error) {
	ds, err := replay.LoadDataset(s.Execution.DatasetPath)
	if err != nil {
		return ds, fmt.Errorf("%w: execution suite unavailable or invalid", ErrRejected)
	}
	if err := ds.CheckRequirements(replay.GateRequirements); err != nil {
		return ds, fmt.Errorf("%w: execution suite is too small for a gate", ErrRejected)
	}
	return ds, nil
}

// executionIdentity is what a receipt binds about the replay gate: the dataset
// digest, the runner, its configuration, the threshold and the repetitions.
// Any change gives old receipts a different evaluator digest.
func (s *Service) executionIdentity() (string, error) {
	ds, err := s.executionDataset()
	if err != nil {
		return "", err
	}
	policy, reps, err := s.Execution.settings()
	if err != nil {
		return "", fmt.Errorf("%w: execution policy invalid", ErrRejected)
	}
	runner, err := replay.Canonical(s.Execution.runner().Identity())
	if err != nil {
		return "", fmt.Errorf("execution runner identity: %w", err)
	}
	return Digest(fmt.Appendf(nil, "execution-v1/%s/%s/%v/%d/%s/%t", ds.Digest(), runner, policy.PassThreshold, reps, s.Execution.SeedPolicy, s.Execution.RequireProof)), nil
}

// ReplayJob describes one comparison. The candidate is a staged private
// candidate (CandidateID) or a release (ReleaseID). An empty baseline is the
// explicit no-knowledge arm of a workspace with no release.
type ReplayJob struct {
	EvaluationID      string
	Dataset           replay.Dataset
	Runner            replay.Runner
	Policy            replay.GatePolicy
	Repetitions       int
	SeedPolicy        string
	BaselineReleaseID string
	CandidateID       string
	ReleaseID         string
	Actor             string
	// candidate is set by the gate, which already holds the reader and the
	// tree digest.
	candidate  *index.EvaluationReader
	treeDigest string
	sha        string
	generation *int64
}

// ErrReplayTarget means a baseline, candidate or release named by a job does
// not exist for this workspace or cannot be read now. A name from another
// workspace is indistinguishable from a missing one.
var ErrReplayTarget = errors.New("publication: replay target not found")

type releaseRef struct{ sha, tree string }

func (s *Service) release(ctx context.Context, id string) (releaseRef, error) {
	var r releaseRef
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var pruned bool
		err := tx.QueryRow(ctx, `SELECT git_sha,tree_digest,pruned_at IS NOT NULL FROM knowledge_releases WHERE workspace_id=$1 AND id::text=$2`, s.Workspace, id).Scan(&r.sha, &r.tree, &pruned)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReplayTarget
		}
		if err == nil && pruned {
			return ErrReleasePruned
		}
		return err
	})
	return r, err
}

// CandidateReader binds a reader to a staged, unexpired private candidate of
// this workspace. It is a trusted capability for an evaluation: the HTTP API,
// the MCP server and the agent runtime hold a Public reader, which has no
// method that names a candidate.
func (s *Service) CandidateReader(ctx context.Context, candidateID string) (index.EvaluationReader, string, error) {
	var op, tree string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT coalesce(operation_id::text,''),tree_digest FROM publication_candidates
			WHERE workspace_id=$1 AND id::text=$2 AND expires_at>clock_timestamp()`, s.Workspace, candidateID).Scan(&op, &tree)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReplayTarget
		}
		return err
	})
	if err != nil {
		return index.EvaluationReader{}, "", err
	}
	return s.Index.CandidateForEvaluation(s.Workspace, candidateID, op), tree, nil
}

// Replay runs one comparison and records its receipt. It is idempotent on the
// evaluation id: a repeat with the same payload reuses the stored trials, and
// an interrupted run resumes.
func (s *Service) Replay(ctx context.Context, job ReplayJob) (replay.Receipt, replay.Report, replay.Decision, error) {
	var none replay.Decision
	if s.DB == nil || s.Index == nil {
		return replay.Receipt{}, replay.Report{}, none, ErrRejected
	}
	runner := job.Runner
	if runner == nil {
		runner = replay.FixtureRunner{}
	}
	base, err := s.Baseline(ctx)
	if err != nil {
		return replay.Receipt{}, replay.Report{}, none, err
	}
	generation := base.Generation
	if job.generation != nil {
		generation = *job.generation
	}
	engine := s.engine()
	mk := func(rd index.EvaluationReader) replay.KnowledgeReader {
		return replay.RetrievalReader{Engine: engine, Source: retrieval.EvaluationSource(rd)}
	}
	var baseline, candidate replay.Side
	if job.BaselineReleaseID == "" {
		baseline = replay.Side{Ref: replay.ArmRef{Arm: replay.ArmBaseline, Empty: true}, Reader: replay.EmptyReader{}}
	} else {
		rel, err := s.release(ctx, job.BaselineReleaseID)
		if err != nil {
			return replay.Receipt{}, replay.Report{}, none, err
		}
		baseline = replay.Side{Ref: replay.ArmRef{Arm: replay.ArmBaseline, ReleaseID: job.BaselineReleaseID, SHA: rel.sha, TreeDigest: rel.tree},
			Reader: mk(s.Index.BaselineForEvaluation(s.Workspace, job.BaselineReleaseID, rel.sha))}
	}
	kind := replay.CandidatePrivate
	switch {
	case job.candidate != nil:
		candidate = replay.Side{Ref: replay.ArmRef{Arm: replay.ArmCandidate, CandidateID: job.CandidateID, SHA: job.sha, TreeDigest: job.treeDigest}, Reader: mk(*job.candidate)}
	case job.CandidateID != "":
		rd, tree, err := s.CandidateReader(ctx, job.CandidateID)
		if err != nil {
			return replay.Receipt{}, replay.Report{}, none, err
		}
		candidate = replay.Side{Ref: replay.ArmRef{Arm: replay.ArmCandidate, CandidateID: job.CandidateID, TreeDigest: tree}, Reader: mk(rd)}
	case job.ReleaseID != "":
		kind = replay.CandidateRelease
		rel, err := s.release(ctx, job.ReleaseID)
		if err != nil {
			return replay.Receipt{}, replay.Report{}, none, err
		}
		candidate = replay.Side{Ref: replay.ArmRef{Arm: replay.ArmCandidate, ReleaseID: job.ReleaseID, SHA: rel.sha, TreeDigest: rel.tree},
			Reader: mk(s.Index.BaselineForEvaluation(s.Workspace, job.ReleaseID, rel.sha))}
	default:
		return replay.Receipt{}, replay.Report{}, none, fmt.Errorf("%w: name a candidate or a release", ErrReplayTarget)
	}
	req := replay.ReplayRequest{EvaluationID: job.EvaluationID, DatasetDigest: job.Dataset.Digest(), BaselineReleaseID: job.BaselineReleaseID,
		CandidateID: job.CandidateID, ReleaseID: job.ReleaseID, SeedPolicy: job.SeedPolicy, Repetitions: job.Repetitions}
	h := replay.Harness{Runner: runner}
	req, err = h.Prepare(job.Dataset, req)
	if err != nil {
		return replay.Receipt{}, replay.Report{}, none, err
	}
	store := s.replayStore()
	c, err := store.Begin(ctx, job.Dataset, replay.ComparisonSpec{Request: req, Runner: runner.Identity(), Baseline: baseline.Ref, Candidate: candidate.Ref,
		CandidateKind: kind, PolicyDigest: s.PolicyDigest, RankingDigest: engine.Config.Digest(), Generation: generation, Actor: job.Actor})
	if err != nil {
		return replay.Receipt{}, replay.Report{}, none, err
	}
	h.Recorder = store.Recorder(c)
	rep, err := h.Run(ctx, job.Dataset, c.Spec.Request, baseline, candidate)
	if err != nil {
		return replay.Receipt{}, replay.Report{}, none, err
	}
	policy := job.Policy
	if policy.PassThreshold == 0 && !runner.Identity().Live {
		policy = replay.DeterministicPolicy
	}
	dec := replay.Decide(rep, policy)
	receipt, err := store.Finish(ctx, c, rep, dec)
	return receipt, rep, dec, err
}

// executionGate replays the candidate against the pinned baseline with the
// release gate's own configuration. It returns a stable rejection reason, or
// "" when the replay passes.
func (s *Service) executionGate(ctx context.Context, receipt Receipt, base Baseline, candidate index.EvaluationReader) (string, error) {
	ds, err := s.executionDataset()
	if err != nil {
		return "execution-suite", nil
	}
	policy, reps, err := s.Execution.settings()
	if err != nil {
		return "execution-policy", nil
	}
	job := ReplayJob{EvaluationID: "gate:" + receipt.CandidateID, Dataset: ds, Runner: s.Execution.runner(), Policy: policy, Repetitions: reps,
		SeedPolicy: s.Execution.SeedPolicy, CandidateID: receipt.CandidateID, Actor: "publication", candidate: &candidate, treeDigest: receipt.TreeDigest, sha: receipt.SHA, generation: &base.Generation}
	if base.ReleaseID != "" && base.SHA != "" {
		job.BaselineReleaseID = base.ReleaseID
	}
	_, _, dec, err := s.Replay(ctx, job)
	if err != nil {
		return "", err
	}
	switch dec.Outcome {
	case replay.DecisionPass:
		return "", nil
	case replay.DecisionUnavailable:
		return "execution-unavailable", nil
	}
	return "execution-regression", nil
}

// verifyExecutionReceipt is the promotion fence of the replay gate. A release
// is installed only when its candidate has a finished comparison that is still
// bound to this baseline, generation, policy and dataset, that still matches
// its stored trials, and that the gate policy passes. A missing, stale,
// tampered or failing comparison keeps the active revision where it is.
func (s *Service) verifyExecutionReceipt(ctx context.Context, candidateID string, receipt Receipt, expectedGeneration int64) error {
	ds, err := s.executionDataset()
	if err != nil {
		return err
	}
	policy, _, err := s.Execution.settings()
	if err != nil {
		return fmt.Errorf("%w: execution policy invalid", ErrRejected)
	}
	store := s.replayStore()
	var rec replay.Receipt
	var rep replay.Report
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		found, ok, err := store.LatestReceiptTx(ctx, tx, replay.CandidatePrivate, candidateID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: no execution receipt", ErrStale)
		}
		rec, rep, err = store.VerifyTx(ctx, tx, ds, found.ComparisonID)
		return err
	})
	switch {
	case errors.Is(err, replay.ErrReceiptTampered), errors.Is(err, replay.ErrDatasetDrift):
		return fmt.Errorf("%w: execution receipt does not match its trials", ErrRejected)
	case err != nil:
		return err
	}
	bound := rec.BaselineSHA == receipt.Baseline.SHA && rec.Generation == expectedGeneration && rec.PolicyDigest == s.PolicyDigest &&
		rec.CandidateID == candidateID && rec.CandidateTree == receipt.TreeDigest && rec.DatasetDigest == ds.Digest() && rec.RankingDigest == s.engine().Config.Digest()
	if !bound {
		return fmt.Errorf("%w: execution receipt is bound to another baseline or configuration", ErrStale)
	}
	if rec.Outcome != replay.ReceiptPass || replay.Decide(rep, policy).Outcome != replay.DecisionPass {
		return fmt.Errorf("%w: execution replay did not pass", ErrRejected)
	}
	return nil
}

// executionProofTx decides whether the replay of a release proves a gap. It is
// the only place execution proof is granted. The release is read back, so a
// proof is bound to the release the receipt was produced for.
func (s *Service) executionProofTx(ctx context.Context, tx pgx.Tx, release, gap string) (replay.Proof, error) {
	if !s.Execution.Enabled {
		return replay.Proof{Reason: "execution-disabled"}, nil
	}
	ds, err := s.executionDataset()
	if err != nil {
		return replay.Proof{Reason: "execution-suite"}, nil
	}
	policy, _, err := s.Execution.settings()
	if err != nil {
		return replay.Proof{Reason: "execution-policy"}, nil
	}
	// The receipt that installed the release now, as reconcile reads it: a
	// re-promotion or rollback sets a new active receipt on the same release
	// row, and the proof must come from the comparison made under it.
	var candidate string
	if err := tx.QueryRow(ctx, `SELECT coalesce(CASE WHEN w.active_release_id=l.id THEN w.active_publication_receipt_id END, l.receipt_id)::text
        FROM knowledge_releases l JOIN workspaces w ON w.id=l.workspace_id WHERE l.workspace_id=$1 AND l.id=$2`, s.Workspace, release).Scan(&candidate); err != nil {
		return replay.Proof{}, err
	}
	store := s.replayStore()
	rec, ok, err := store.LatestReceiptTx(ctx, tx, replay.CandidatePrivate, candidate)
	if err != nil {
		return replay.Proof{}, err
	}
	if !ok {
		return replay.Proof{Reason: "comparison-missing"}, nil
	}
	return store.ProveGapTx(ctx, tx, ds, policy, rec.ComparisonID, gap)
}

// proofFor returns the proof kind a gap may be verified with, or "" when it
// may not be verified now. A gap with an explicit execution link needs
// execution proof, and retrieval proof alone never verifies it. With
// RequireProof, every gap needs it. The comparison id is set for execution
// proof.
func (s *Service) proofFor(ctx context.Context, tx pgx.Tx, release, gap string, reports [2]evaluations.Report, targets []string) (kind, comparison string, err error) {
	linked, err := s.replayStore().HasLinksTx(ctx, tx, gap)
	if err != nil {
		return "", "", err
	}
	if linked || s.Execution.RequireProof {
		p, err := s.executionProofTx(ctx, tx, release, gap)
		if err != nil || !p.Proven {
			return "", "", err
		}
		return "execution", p.ComparisonID, nil
	}
	if !evaluations.ProvesImprovement(reports[0], reports[1], targets) {
		return "", "", nil
	}
	return "retrieval", "", nil
}

// ReleaseRef checks that a release id names a release of this workspace.
func (s *Service) ReleaseRef(ctx context.Context, id string) (string, error) {
	rel, err := s.release(ctx, id)
	return rel.sha, wrapOp("release ref", err)
}

// LinkGap records the explicit link between a gap and a case of a dataset.
func (s *Service) LinkGap(ctx context.Context, gapID string, ds replay.Dataset, caseID, actor string) (bool, error) {
	return s.replayStore().LinkGap(ctx, gapID, ds, caseID, actor)
}

// ReplayView is the metadata of one recorded comparison.
func (s *Service) ReplayView(ctx context.Context, id string) (replay.View, error) {
	return s.replayStore().Get(ctx, id)
}
