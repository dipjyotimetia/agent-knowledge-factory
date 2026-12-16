package workflows

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// InvestigationActivities are the activities of the investigation
// workflows. Each step runs under a lease from Store, and errors leave through
// safeActivityError so no forge, model or database detail reaches history.
// Reminder (default 7 days) and ParkAfter (default 30 days) are the review
// clock; PauseIntake stops the drain from enqueuing gaps.
type InvestigationActivities struct {
	Store       investigation.Store
	Steps       Steps
	Starter     AttemptStarter
	Reminder    time.Duration
	ParkAfter   time.Duration
	PauseIntake bool
	// Now is the clock the review check reads. Nil uses time.Now.
	Now func() time.Time
	// Agentic is the bounded curator for attempts (the agentic curator). The prepare step
	// refuses to run without it. A nil Provider leaves the configured
	// deterministic extractors as the only proposal source.
	// BoundWorkspace refuses an activity whose input names another workspace.
	BoundWorkspace string
	Agentic        *Agentic
	// Escalation is the review SLA (review.escalate_after). The zero value is
	// off and leaves the review wait unchanged.
	Escalation ReviewEscalation
	// RetentionBatch is how many rows one retention statement deletes. Zero
	// is the default, 1000. Production wiring sets it from AKF_RETENTION_BATCH
	// (config.Process.RetentionBatch).
	RetentionBatch int
}

// PrepareInvestigation runs the curator for the attempt and records its
// proposal. It reports whether the decision is actionable, that is, whether
// a pull request should be opened.
func (a *InvestigationActivities) PrepareInvestigation(ctx context.Context, in investigation.Input) (bool, error) {
	var actionableResult bool
	err := a.executeStep(ctx, in, "prepare", func(ctx context.Context, lease investigation.Lease) error {
		if lease.Done {
			attempt, err := a.Store.Get(ctx, in)
			actionableResult = attempt.ProposalID != ""
			return err
		}
		// The proposal can only be opened on the pinned release. When the
		// default branch has moved past it, nothing this attempt proposes
		// could be opened, so it waits for the next release instead of
		// spending its evidence fetch and model budget.
		if stale, err := a.baseAdvanced(ctx, in); err != nil {
			return err
		} else if stale {
			actionableResult = false
			return a.Store.DeferStaleBase(ctx, lease)
		}
		evidence, err := a.Store.Evidence(ctx, in, a.evidenceLoader())
		if err != nil {
			return err
		}
		t := a.attempt(in)
		t.evidence = evidence
		prepared, err := t.prepare(ctx, in.GapID)
		if err != nil {
			return err
		}
		actionableResult = actionable(prepared.Decision)
		state, reason := investigation.StateRunning, "prepared"
		if !actionableResult {
			state, reason = investigation.StateCompleted, investigation.ResultNoProposal
			if prepared.State == domain.StateTriaged && retryableAbstain(prepared.Proposal.Conflicts) {
				reason = investigation.ResultTransient
			}
		}
		return a.Store.Finish(ctx, lease, state, reason, prepared.PropID)
	})
	return actionableResult, err
}

// evidenceLoader is the configured fetcher, or the static evidence when there
// is none. Static evidence still passes the per-document access check when it
// is stored. It is cloned, so an attempt never holds the configured slice.
func (a *InvestigationActivities) evidenceLoader() EvidenceLoader {
	if a.Steps.FetchEvidence != nil {
		return a.Steps.FetchEvidence
	}
	return func(context.Context, investigation.SourceCheck) ([]curator.Evidence, []investigation.Skip, error) {
		return slices.Clone(a.Steps.Evidence), nil, nil
	}
}

// baseAdvanced reports whether the forge's default branch head differs from
// the attempt's pinned release. Without a forge it reports false.
func (a *InvestigationActivities) baseAdvanced(ctx context.Context, in investigation.Input) (bool, error) {
	if a.Steps.Publisher == nil {
		return false, nil
	}
	base, err := a.Store.BaseSHA(ctx, in)
	if err != nil {
		return false, err
	}
	head, err := a.Steps.Publisher.DefaultHead(ctx)
	if err != nil {
		return false, err
	}
	return head != base, nil
}

// OpenInvestigation opens, or adopts, the pull request of a prepared
// proposal and moves the attempt to review.
func (a *InvestigationActivities) OpenInvestigation(ctx context.Context, in investigation.Input) error {
	return a.executeStep(ctx, in, "open", func(ctx context.Context, lease investigation.Lease) error {
		if lease.Done {
			return nil
		}
		t := a.attempt(in)
		gap, err := t.steps.Gaps.Status(ctx, in.WorkspaceID, in.GapID)
		if err != nil {
			return err
		}
		prepared, err := t.loadPrepared(ctx, gap)
		if err != nil {
			return err
		}
		if prepared.PropID != in.AttemptID || len(prepared.Proposal.Claims) == 0 {
			return investigation.ErrMismatch
		}
		if err := a.ensurePull(ctx, t, prepared); err != nil {
			if errors.Is(err, publish.ErrPRBaseAdvanced) {
				return a.Store.RequeueStaleBase(ctx, lease)
			}
			return err
		}
		return a.Store.Finish(ctx, lease, investigation.StateReview, "awaiting-review", prepared.PropID)
	})
}

func (a *InvestigationActivities) ensurePull(ctx context.Context, t *attempt, prepared Prepared) error {
	steps, in := t.steps, t.in
	// A reviewer's rejection is final for this proposal: it is never opened,
	// adopted or mapped again.
	if declined, err := steps.proposalDeclined(ctx, prepared.PropID); err != nil {
		return err
	} else if declined {
		return publication.ErrRejected
	}
	if steps.Feedback != nil && steps.Feedback.DB != nil && steps.DB != nil {
		// A cited observation that expired or was dismissed since the proposal
		// was prepared must not reach a pull request.
		err := steps.DB.WithWorkspace(ctx, in.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
			return steps.Feedback.GateTx(ctx, tx, in.WorkspaceID, prepared.PropID)
		})
		if errors.Is(err, feedback.ErrStaleFeedback) {
			return publication.ErrRejected
		}
		if err != nil {
			return err
		}
	}
	edits, diff, err := proposalEdits(prepared)
	if err != nil {
		return err
	}
	note, err := t.reviewNote(ctx)
	if err != nil {
		return err
	}
	full := maps.Clone(prepared.Files)
	maps.Copy(full, edits)
	req := publish.Request{ExpectedBase: prepared.BaseSHA, TreeDigest: publish.TreeDigest(full), Branch: "curator/" + in.AttemptID,
		Files: edits, Title: prTitle(prepared.Proposal), Body: prBodyWith(prepared.Proposal, diff, note)}
	if err := scanPullRequest(req.Title, req.Body, req.Files); err != nil {
		return err
	}
	// Everything the forge would refuse without a call is refused here,
	// before the reservation records that a pull request may exist.
	if err := publish.CheckRequestText(req); err != nil {
		return err
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	digest := publication.Digest(raw)
	prior, err := a.Store.PriorPR(ctx, in, digest, req.Branch)
	if err != nil {
		return err
	}
	// evaluated is true only when the release gate passed this tree in this
	// step. Only then may the new pull request be offered for auto-merge.
	evaluated := false
	if !prior {
		retried, err := a.Store.RetriedPR(ctx, in)
		if err != nil {
			return err
		}
		if err = steps.Publication.PinProposal(ctx, prepared.PropID, prepared.BaseSHA); err != nil {
			return err
		}
		receipt, err := steps.Publication.EvaluateCandidate(ctx, prepared.PropID, prepared.BaseSHA, full)
		switch {
		case retried && errors.Is(err, publication.ErrStale):
			// An operator retry of a pending pull request after the base
			// moved: the gate cannot pass this tree any more, but a pull
			// request may already exist on the branch, so a moved base is no
			// proof that none does. The forge may only adopt that pull
			// request; it never opens one, and with none it reports the stale
			// base. The reservation stays as the retry left it, so a retry of
			// this step decides again. The adopted pull request is barred from
			// auto-merge before the forge is asked.
			req.AdoptOnly = true
			if err := steps.barAutoMerge(ctx, prepared.PropID, auditEvaluationStale); err != nil {
				return err
			}
		case errors.Is(err, publication.ErrStale):
			return publish.ErrPRBaseAdvanced
		case err != nil:
			return err
		default:
			evaluated = true
			if err = a.Store.ReservePR(ctx, in, digest, req.Branch, receipt.CandidateID); err != nil {
				return err
			}
		}
	}
	result, err := steps.Publisher.CreatePullRequest(ctx, req)
	if err != nil {
		return err
	}
	if err = steps.Publication.RecordMapping(ctx, prepared.PropID, prepared.BaseSHA, result); err != nil {
		return err
	}
	steps.considerAutoMerge(ctx, prepared, result.Number, result.HeadSHA, evaluated)
	if err = a.Store.CompletePR(ctx, in); err != nil {
		return err
	}
	current, err := steps.Gaps.Status(ctx, in.WorkspaceID, in.GapID)
	if err != nil {
		return err
	}
	if domain.CanTransition(current.State, domain.StateAwaitingReview) {
		_, err = steps.Gaps.Transition(ctx, in.WorkspaceID, in.GapID, domain.StateAwaitingReview, "curator", "PR awaiting review")
	}
	return err
}

// attempt builds the state of one investigation attempt over the shared
// steps. Each call returns a new value, so two activity calls never share
// per-attempt state.
func (a *InvestigationActivities) attempt(in investigation.Input) *attempt {
	t := &attempt{steps: &a.Steps, in: in, agentic: a.Steps.Agentic}
	if a.Agentic != nil {
		agentic := *a.Agentic
		agentic.Store = a.Store
		t.agentic = &agentic
	}
	t.loadCorpus = func(ctx context.Context) (string, map[string]string, error) {
		sha, err := a.Store.BaseSHA(ctx, in)
		if err != nil {
			return "", nil, err
		}
		files, err := a.Steps.Publication.Forge.Tree(ctx, sha)
		return sha, files, err
	}
	t.selectFeedback = func(ctx context.Context) ([]string, error) {
		feedback, err := a.Store.Feedback(ctx, in)
		if err != nil {
			return nil, err
		}
		doc, err := (traces.Store{DB: a.Store.DB}).GetForInvestigation(ctx, in.WorkspaceID, in.AttemptID)
		if err != nil {
			return nil, err
		}
		return append(feedback, traces.HumanAsks(doc)...), nil
	}
	t.feedbackIDs = func(ctx context.Context) ([]string, error) { return a.Store.FeedbackIDs(ctx, in) }
	return t
}

// allow refuses a workspace other than the one this worker is bound to. Every
// exported activity calls it first; the store's own workspace comparison
// stays behind it.
func (a *InvestigationActivities) allow(ws string) error {
	if err := workspace.Allows(a.BoundWorkspace, ws); err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), "workspace_refused", err)
	}
	return nil
}

func (a *InvestigationActivities) executeStep(ctx context.Context, in investigation.Input, kind string, run func(context.Context, investigation.Lease) error) error {
	if err := a.allow(in.WorkspaceID); err != nil {
		return err
	}
	result := "error"
	defer func() { telemetry.InvestigationSteps.Inc(kind, result) }()
	raw, err := json.Marshal(in)
	if err != nil {
		return safeActivityError(ctx, err)
	}
	lease, err := a.acquireLease(ctx, in, kind, publication.Digest(raw))
	if err != nil {
		return safeActivityError(ctx, err)
	}
	if lease.Done {
		return safeActivityError(ctx, run(ctx, lease))
	}
	heartbeatCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var lost atomic.Bool
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		ticker := time.NewTicker(leaseRenewEvery)
		defer ticker.Stop()
		renewed := time.Now()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				err := a.Store.Renew(heartbeatCtx, lease)
				switch {
				case err == nil:
					renewed = time.Now()
				case errors.Is(err, investigation.ErrStale), errors.Is(err, investigation.ErrMismatch), time.Since(renewed) >= leaseRenewGrace:
					// The lease is gone, or about to expire with no renewal:
					// another worker may take the step over, so this one stops.
					lost.Store(true)
					cancel()
					return
				default:
					// A transient renewal failure (a statement timeout, a
					// failover) leaves the lease valid for a while yet.
					slog.WarnContext(ctx, "investigation lease renewal failed; retrying", "attempt", in.AttemptID, "step", lease.Kind, "error_type", fmt.Sprintf("%T", err))
				}
				activity.RecordHeartbeat(heartbeatCtx, in.AttemptID)
			}
		}
	}()
	safe := safeActivityError(ctx, run(a.Store.Fence(heartbeatCtx, lease), lease))
	if safe != nil && lost.Load() && ctx.Err() == nil {
		// The step was stopped because its lease was lost, not because the
		// activity was cancelled. Its error (a cancelled model or forge
		// call, with its URL) never reaches history: the step is retried.
		safe = temporal.NewApplicationError("investigation lease lost", "retryable")
	}
	if safe == nil {
		result = "ok"
	}
	if safe != nil && ctx.Err() != nil {
		// The activity was cancelled (worker shutdown, workflow cancel or
		// timeout). Whatever the step returned was caused by that, so the
		// lease is handed back as pending, never as a terminal failure.
		a.releaseLease(ctx, in, lease, "cancelled", false)
		return safe
	}
	if appErr, ok := errors.AsType[*temporal.ApplicationError](safe); ok {
		a.releaseLease(ctx, in, lease, appErr.Type(), appErr.NonRetryable())
		if !appErr.NonRetryable() && activity.IsActivity(ctx) {
			delay := max(investigationRetryDelay(activity.GetInfo(ctx).Attempt), appErr.NextRetryDelay())
			return temporal.NewApplicationErrorWithOptions(appErr.Message(), appErr.Type(),
				temporal.ApplicationErrorOptions{NextRetryDelay: delay})
		}
	}
	return safe
}

// releaseLease hands a failed step's lease back. It is best effort: an
// unreleased lease expires and the retry acquires it again. It runs on a
// context detached from the activity's cancellation, so a cancelled activity
// still frees its lease instead of making the retry wait for expiry.
func (a *InvestigationActivities) releaseLease(ctx context.Context, in investigation.Input, lease investigation.Lease, code string, terminal bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := a.Store.Release(ctx, lease, code, terminal); err != nil {
		slog.WarnContext(ctx, "investigation lease not released", "attempt", in.AttemptID, "step", lease.Kind, "error_type", fmt.Sprintf("%T", err))
	}
}

// leaseRenewEvery is how often a held step lease is renewed, and
// leaseRenewGrace how long renewals may keep failing before the step gives the
// lease up. Both are well inside the 45 second lease.
var (
	leaseRenewEvery = 10 * time.Second
	leaseRenewGrace = 30 * time.Second
)

func (a *InvestigationActivities) acquireLease(ctx context.Context, in investigation.Input, kind, digest string) (investigation.Lease, error) {
	for {
		lease, err := a.Store.Acquire(ctx, in, kind, digest)
		if !errors.Is(err, investigation.ErrBusy) {
			return lease, err
		}
		if activity.IsActivity(ctx) {
			activity.RecordHeartbeat(ctx, in.AttemptID)
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return investigation.Lease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// now reads the activities' clock.
func (a *InvestigationActivities) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func investigationRetryDelay(attempt int32) time.Duration {
	delay := min(30*time.Second, time.Second*time.Duration(1<<min(5, max(0, attempt-1))))
	var bytes [2]byte
	if _, err := rand.Read(bytes[:]); err == nil {
		delay += time.Duration(binary.LittleEndian.Uint16(bytes[:])%500) * time.Millisecond
	}
	return delay
}

// safeActivityError maps an activity's error to one safe for workflow
// history. ctx is the activity's context: a context.Canceled passes through
// only when that context is itself done (the activity was cancelled). A
// cancellation of some inner call while the activity is still alive is
// retried instead, so Temporal does not record the activity as cancelled.
func safeActivityError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		if ctx.Err() != nil {
			return err
		}
		return temporal.NewApplicationError("retryable investigation operation", "retryable")
	}
	switch {
	case errors.Is(err, investigation.ErrMismatch), errors.Is(err, publication.ErrIdentity):
		return temporal.NewNonRetryableApplicationError("investigation identity rejected", "identity", nil)
	case errors.Is(err, investigation.ErrBudget):
		// The step was leased MaxStepAttempts times: retries are refused, but
		// the cause was the infrastructure that failed those leases.
		return temporal.NewNonRetryableApplicationError("investigation step budget exhausted", "budget", nil)
	case errors.Is(err, investigation.ErrTerminal),
		errors.Is(err, publication.ErrRejected), errors.Is(err, publish.ErrStaleBase), errors.Is(err, publish.ErrUnsafeTree), errors.Is(err, publish.ErrPRMismatch),
		errors.Is(err, errProposalDoesNotApply):
		return temporal.NewNonRetryableApplicationError("investigation validation rejected", "validation", nil)
	default:
		var netErr net.Error
		if errors.As(err, &netErr) || errors.Is(err, investigation.ErrStale) || errors.Is(err, investigation.ErrBusy) {
			return temporal.NewApplicationError("retryable investigation operation", "retryable")
		}
		var status *publish.HTTPError
		if errors.As(err, &status) && status.RateLimited {
			// A primary or secondary rate limit passes. Wait at least what the
			// forge asked for, and at least 30 seconds, but no more than ten
			// minutes per retry.
			return temporal.NewApplicationErrorWithOptions("forge rate limited", "rate-limited",
				temporal.ApplicationErrorOptions{NextRetryDelay: min(max(status.RetryAfter, 30*time.Second), 10*time.Minute)})
		}
		if errors.As(err, &status) && status.Status >= 400 && status.Status < 500 && status.Status != http.StatusUnauthorized &&
			status.Status != http.StatusTooManyRequests && status.Status != http.StatusRequestTimeout && status.Status != http.StatusConflict {
			return temporal.NewNonRetryableApplicationError("forge request rejected", "forge-rejected", nil)
		}
		if permissionDenied(err) {
			return temporal.NewNonRetryableApplicationError("forge or model permission denied", "permission", nil)
		}
		return temporal.NewApplicationError("investigation operation incomplete", "retryable")
	}
}

// permissionDenied reports whether err is an HTTP 403 refusal from the forge,
// the model provider or a source. Every producer exposes a typed status:
// curator.ProviderError for the model provider, *publish.HTTPError for forge
// calls (branch-protection reads included), *publish.InstallationTokenError
// for the GitHub App token exchange, and ingestion.ErrUnauthorized for a
// source's 401 or 403. Embedding failures expose embeddings.StatusError and
// never reach here: retrieval reports them as a VectorError. Error text is
// never parsed.
func permissionDenied(err error) bool {
	if provider, ok := errors.AsType[curator.ProviderError](err); ok {
		return provider.ProviderStatus() == http.StatusForbidden
	}
	if forge, ok := errors.AsType[*publish.HTTPError](err); ok {
		// An expired or revoked forge credential is a configuration
		// problem, not a verdict on the request.
		return forge.Status == http.StatusForbidden || forge.Status == http.StatusUnauthorized
	}
	if mint, ok := errors.AsType[*publish.InstallationTokenError](err); ok {
		return mint.Status == http.StatusForbidden
	}
	return errors.Is(err, ingestion.ErrUnauthorized)
}

// CancelInvestigation records that the attempt's workflow was cancelled.
func (a *InvestigationActivities) CancelInvestigation(ctx context.Context, in investigation.Input) error {
	return a.endInvestigation(ctx, in, investigation.StateCancelled)
}

// FailInvestigation records that the attempt's workflow failed on a
// deterministic verdict. A gap with no pull request fails with it.
func (a *InvestigationActivities) FailInvestigation(ctx context.Context, in investigation.Input) error {
	return a.endInvestigation(ctx, in, investigation.StateFailed)
}

// FailInvestigationTransient records that infrastructure stopped the
// attempt's workflow. The attempt fails; a gap with no pull request returns to
// triaged for the drain's bounded retry.
func (a *InvestigationActivities) FailInvestigationTransient(ctx context.Context, in investigation.Input) error {
	if err := a.allow(in.WorkspaceID); err != nil {
		return err
	}
	return safeActivityError(ctx, a.Store.EndTransient(ctx, in))
}

func (a *InvestigationActivities) endInvestigation(ctx context.Context, in investigation.Input, state string) error {
	if err := a.allow(in.WorkspaceID); err != nil {
		return err
	}
	return safeActivityError(ctx, a.Store.End(ctx, in, state))
}

// CheckInvestigationReview reads the attempt's pull request and moves the
// attempt on: completed on merge or decline, parked after ParkAfter, with a
// reminder after Reminder. reject records a reviewer's rejection first.
func (a *InvestigationActivities) CheckInvestigationReview(ctx context.Context, in investigation.Input, reject bool) (ReviewState, error) {
	var out ReviewState
	if err := a.allow(in.WorkspaceID); err != nil {
		return out, err
	}
	err := heartbeatWhile(ctx, func(ctx context.Context) error {
		var callErr error
		out, callErr = a.checkInvestigationReview(ctx, in, reject)
		return callErr
	})
	return out, err
}

func (a *InvestigationActivities) checkInvestigationReview(ctx context.Context, in investigation.Input, reject bool) (ReviewState, error) {
	review, err := a.Store.ReviewClock(ctx, in)
	out := ReviewState{State: review.State, ReviewAt: review.At, Reminded: review.Reminded}
	if err != nil {
		return out, safeActivityError(ctx, err)
	}
	if out.State != investigation.StateReview && out.State != investigation.StateParked {
		return out, nil
	}
	reminder, park := a.Reminder, a.ParkAfter
	if reminder <= 0 {
		reminder = 7 * 24 * time.Hour
	}
	if park <= 0 {
		park = 30 * 24 * time.Hour
	}
	// A reject signal is persisted before the forge is read, so a forge that
	// stays down cannot lose it. A persisted rejection stands without the
	// signal: after a restart, a continue-as-new or an operator retry the
	// check resumes disarming.
	if reject {
		if err := a.Steps.requestDecline(ctx, review.ProposalID); err != nil {
			return out, safeActivityError(ctx, err)
		}
	}
	declined, err := a.Steps.proposalDeclined(ctx, review.ProposalID)
	if err != nil {
		return out, safeActivityError(ctx, err)
	}
	reject = reject || declined
	elapsed := a.now().Sub(out.ReviewAt)
	if out.State == investigation.StateReview && elapsed >= park {
		err = a.Store.Transition(ctx, in, out.State, investigation.StateParked, "review-expired")
		if err != nil {
			return out, safeActivityError(ctx, err)
		}
		out.State = investigation.StateParked
	}
	// A parked attempt still watches its pull request, so a later merge or
	// close ends it exactly as a reviewed one would and releases the gap. A
	// forge error on a routine parked check is not a failure: the next check
	// tries again. An explicit rejection still checks the forge so a merge
	// takes precedence.
	status, err := a.Steps.Publication.ReviewPR(ctx, review.ProposalID)
	if err != nil {
		if out.State == investigation.StateParked && !reject {
			return out, nil
		}
		return out, safeActivityError(ctx, err)
	}
	// Called with the opt-in off as well, so a pull request armed before an
	// operator turned non-skill auto-merge off is disarmed.
	// A parked pull request is never newly armed, but one that is still armed
	// is re-checked like any other: a head pushed after the evaluation or a
	// gate that now fails disarms it. The kill switch and the opt-in turned
	// off still disarm it.
	parkedArmable := out.State == investigation.StateParked && a.Steps.AutoMerge.Enabled && !a.Steps.AutoMerge.Killed
	if status.MergeSHA == "" && status.State != "closed" && !reject {
		if parkedArmable {
			a.Steps.considerParkedAutoMerge(ctx, review.ProposalID, status.Number)
		} else {
			a.Steps.considerStoredAutoMerge(ctx, review.ProposalID, status.Number)
		}
	}
	if status.MergeSHA != "" {
		if err = a.captureMerged(ctx, in, review.ProposalID, status); err != nil {
			return out, safeActivityError(ctx, err)
		}
		_, err = a.Steps.Publication.RequestRelease(ctx, publication.Request{Trigger: "pr-merge", PRNumber: status.Number})
		if err != nil {
			return out, safeActivityError(ctx, err)
		}
		err = a.Store.Transition(ctx, in, out.State, investigation.StateCompleted, "merge-observed")
		out.State = investigation.StateCompleted
		return out, safeActivityError(ctx, err)
	}
	if status.State == "closed" || reject {
		if status.State != "closed" {
			// A rejected pull request stays open on the forge. The rejection
			// is persisted first (the proposal is marked rejected and audited),
			// so no later step arms or adopts the pull request, and a later
			// check or an operator retry resumes this path. Then GitHub
			// auto-merge is disarmed so it cannot merge and publish later.
			// Until that succeeds the rejection is not completed: the check
			// fails, each failure is audited, and the next check tries again.
			if err := a.Steps.declineProposal(ctx, review.ProposalID); err != nil {
				return out, safeActivityError(ctx, err)
			}
			if err := a.Steps.disarmAutoMerge(ctx, review.ProposalID, status.Number); err != nil {
				return out, safeActivityError(ctx, err)
			}
		}
		current, err := a.Steps.Gaps.Status(ctx, in.WorkspaceID, in.GapID)
		if err != nil {
			return out, safeActivityError(ctx, err)
		}
		if domain.CanTransition(current.State, domain.StateRejected) {
			actor, err := a.Steps.declineActor(ctx, review.ProposalID)
			if err != nil {
				return out, safeActivityError(ctx, err)
			}
			if _, err = a.Steps.Gaps.Transition(ctx, in.WorkspaceID, in.GapID, domain.StateRejected, actor, "review declined"); err != nil {
				return out, safeActivityError(ctx, err)
			}
		}
		if err = a.disposeFeedback(ctx, in, review.ProposalID, feedback.DispositionRejected); err != nil {
			return out, safeActivityError(ctx, err)
		}
		err = a.Store.Transition(ctx, in, out.State, investigation.StateCompleted, "review-declined")
		out.State = investigation.StateCompleted
		return out, safeActivityError(ctx, err)
	}
	out.EscalateDue = a.Escalation.due(out.State, elapsed)
	if elapsed >= reminder && !out.Reminded {
		return out, safeActivityError(ctx, a.Store.Remind(ctx, in))
	}
	return out, nil
}

// DrainInvestigationPage enqueues one page of open gaps, dispatches the
// queue and returns the cursor of the next page, or "" when done.
func (a *InvestigationActivities) DrainInvestigationPage(ctx context.Context, in DrainInvestigationsInput) (string, error) {
	if err := a.allow(in.WorkspaceID); err != nil {
		return "", err
	}
	var next string
	err := heartbeatWhile(ctx, func(ctx context.Context) error {
		var callErr error
		next, callErr = a.drainInvestigationPage(ctx, in)
		return callErr
	})
	return next, err
}

func (a *InvestigationActivities) drainInvestigationPage(ctx context.Context, in DrainInvestigationsInput) (string, error) {
	if in.WorkspaceID != a.Store.Workspace {
		return "", safeActivityError(ctx, investigation.ErrMismatch)
	}
	if a.PauseIntake {
		return "", nil
	}
	if in.After == "" {
		if _, _, err := a.Steps.Publication.ProposalBase(ctx); err != nil && !errors.Is(err, publication.ErrHeld) {
			return "", safeActivityError(ctx, err)
		}
		if err := a.Steps.RaiseContradictions(ctx); err != nil {
			return "", safeActivityError(ctx, err)
		}
	}
	ids, err := a.Store.Page(ctx, in.After)
	if err != nil {
		return "", safeActivityError(ctx, err)
	}
	for _, id := range ids {
		if _, err = a.Store.Enqueue(ctx, id); err != nil && !errors.Is(err, investigation.ErrTerminal) {
			return "", safeActivityError(ctx, err)
		}
		activity.RecordHeartbeat(ctx, id)
	}
	if err = a.Starter.Dispatch(ctx); err != nil {
		return "", safeActivityError(ctx, err)
	}
	if len(ids) < 50 {
		return "", nil
	}
	return ids[len(ids)-1], nil
}

// RetainWorkspace enforces the workspace's data retention.
func (a *InvestigationActivities) RetainWorkspace(ctx context.Context, ws string) error {
	if err := a.allow(ws); err != nil {
		return err
	}
	return heartbeatWhile(ctx, func(ctx context.Context) error {
		if ws != a.Store.Workspace {
			return safeActivityError(ctx, investigation.ErrMismatch)
		}
		if err := a.Store.DB.EnforceRetention(ctx, ws, postgres.RetentionOptions{BatchSize: a.retentionBatch(), Heartbeat: func() { activity.RecordHeartbeat(ctx) }}); err != nil {
			return safeActivityError(ctx, fmt.Errorf("retention: %w", err))
		}
		return nil
	})
}

func (a *InvestigationActivities) retentionBatch() int {
	if a.RetentionBatch > 0 {
		return a.RetentionBatch
	}
	return 1000
}

// heartbeatEvery is how often a long activity heartbeats. Every activity
// that heartbeats has a heartbeat timeout of a minute or more.
const heartbeatEvery = 10 * time.Second

// heartbeatWhile records an activity heartbeat while fn runs and returns only
// after the heartbeat goroutine has stopped, so nothing is recorded after the
// activity function returns. It does nothing outside an activity.
func heartbeatWhile(ctx context.Context, fn func(context.Context) error) error {
	if !activity.IsActivity(ctx) {
		return fn(ctx)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(heartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				activity.RecordHeartbeat(ctx)
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	return fn(ctx)
}

// captureMerged records the human edits of a merged proposal (feedback classification) and marks
// its cited feedback merged. It runs before the release is requested and is
// idempotent, so a retried activity adds nothing. A failure retries the whole
// check and so never publishes without the record.
func (a *InvestigationActivities) captureMerged(ctx context.Context, in investigation.Input, proposalID string, status publish.PullRequest) error {
	store := a.Steps.Feedback
	if store == nil || store.DB == nil || proposalID == "" {
		return nil
	}
	t := a.attempt(in)
	gap, err := t.steps.Gaps.Status(ctx, in.WorkspaceID, in.GapID)
	if err != nil {
		return err
	}
	prepared, err := t.loadPrepared(ctx, gap)
	if err != nil {
		return err
	}
	edits, _, err := proposalEdits(prepared)
	if err != nil {
		return err
	}
	base := status.BaseSHA
	if base == "" {
		base = prepared.BaseSHA
	}
	if _, err := captureReview(ctx, store, t.steps.Publication.Forge, in.WorkspaceID, proposalID, edits,
		reviewedPR{Number: status.Number, BaseSHA: base, HeadSHA: status.HeadSHA, MergeSHA: status.MergeSHA}, a.Steps.ReviewAttribution); err != nil {
		return err
	}
	return a.disposeFeedback(ctx, in, proposalID, feedback.DispositionMerged)
}

func (a *InvestigationActivities) disposeFeedback(ctx context.Context, in investigation.Input, proposalID string, to feedback.Disposition) error {
	if a.Steps.Feedback == nil || a.Steps.Feedback.DB == nil || proposalID == "" {
		return nil
	}
	_, err := a.Steps.Feedback.Dispose(ctx, in.WorkspaceID, proposalID, to)
	return err
}
