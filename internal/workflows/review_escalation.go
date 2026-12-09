package workflows

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"
)

// ReviewEscalation is the review SLA of a curator pull request
// (config review.*). With After zero it is off.
type ReviewEscalation struct {
	After         time.Duration
	Reviewers     []string
	TeamReviewers []string
}

// auditActionReviewEscalated is the audit action of one escalation. The
// object revision is the review clock, so one deadline escalates once.
const auditActionReviewEscalated = "review-sla-escalated"

func (e ReviewEscalation) due(state string, elapsed time.Duration) bool {
	return e.After > 0 && state == investigation.StateReview && elapsed >= e.After
}

// EscalateInvestigationReview runs once when a pull request has waited past
// review.escalate_after. It writes an audit event, asks the configured
// reviewers and teams to review the pull request and bumps a metric. It never
// approves, closes or merges, and it does not change the attempt or gap state.
// reviewAt is the review clock the workflow saw: a later clock (a new review
// window) is a new deadline.
func (a *InvestigationActivities) EscalateInvestigationReview(ctx context.Context, in investigation.Input, reviewAt time.Time) error {
	if err := a.allow(in.WorkspaceID); err != nil {
		return err
	}
	if a.Escalation.After <= 0 {
		return nil
	}
	// The forge calls may wait out a rate limit, so the activity heartbeats
	// like every other investigation activity: a dead worker is noticed
	// within the heartbeat timeout, and a cancelled execution stops.
	return heartbeatWhile(ctx, func(ctx context.Context) error {
		return a.escalateInvestigationReview(ctx, in, reviewAt)
	})
}

func (a *InvestigationActivities) escalateInvestigationReview(ctx context.Context, in investigation.Input, reviewAt time.Time) error {
	review, err := a.Store.ReviewClock(ctx, in)
	if err != nil {
		return safeActivityError(ctx, err)
	}
	if !a.Escalation.due(review.State, a.now().Sub(review.At)) || !review.At.Equal(reviewAt) {
		return nil
	}
	revision := review.At.UTC().Format(time.RFC3339Nano)
	// The escalation is claimed before the forge is called. A second
	// execution (a retry after a timeout while the first still runs) finds
	// the claim held or completed and does nothing, so reviewers are asked,
	// the audit event written and the metric bumped once per deadline.
	claim, err := a.Store.ClaimEscalation(ctx, in, revision)
	if errors.Is(err, investigation.ErrDone) {
		return nil
	}
	if err != nil {
		return safeActivityError(ctx, err)
	}
	// Every return below that does not complete the claim releases it, so
	// an activity retry (well inside escalationLease) can claim it again
	// instead of being refused as busy until the next hourly check.
	completed := false
	defer func() {
		if !completed {
			a.releaseEscalation(ctx, in, claim)
		}
	}()
	done, err := a.escalationRecorded(ctx, in, revision)
	if err != nil {
		return safeActivityError(ctx, err)
	}
	if done {
		// Recorded before claims existed: only complete the claim.
		err := a.Store.CompleteEscalation(ctx, claim, nil)
		completed = err == nil
		return safeActivityError(ctx, err)
	}
	number := 0
	if a.Steps.Publication != nil && review.ProposalID != "" {
		pr, err := a.Steps.Publication.ReviewPR(ctx, review.ProposalID)
		if err != nil {
			telemetry.ReviewEscalations.Inc("error")
			return safeActivityError(ctx, err)
		}
		if pr.State != "open" || pr.MergeSHA != "" {
			// A merge or close is the review check's to observe.
			return nil
		}
		number = pr.Number
	}
	result := a.requestReviewers(ctx, number)
	if result == "error" {
		telemetry.ReviewEscalations.Inc(result)
		return temporal.NewApplicationError("review escalation incomplete", "retryable")
	}
	err = a.Store.CompleteEscalation(ctx, claim, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, a.Store.Workspace, audit.Event{
			Actor: "curator", Action: auditActionReviewEscalated, ObjectType: "investigation_attempt", ObjectID: in.AttemptID,
			Revision: revision,
			Details: map[string]any{
				"gap_id": in.GapID, "proposal_id": review.ProposalID, "pr": number, "result": result,
				"escalate_after": a.Escalation.After.String(), "reviewers": a.Escalation.Reviewers, "team_reviewers": a.Escalation.TeamReviewers,
			},
		})
		return err
	})
	if err != nil {
		return safeActivityError(ctx, err)
	}
	completed = true
	telemetry.ReviewEscalations.Inc(result)
	return nil
}

// requestReviewers returns requested, audited (nothing to request), refused
// (the forge cannot or the pull request may not) or error (retry).
func (a *InvestigationActivities) requestReviewers(ctx context.Context, number int) string {
	if len(a.Escalation.Reviewers) == 0 && len(a.Escalation.TeamReviewers) == 0 {
		return "audited"
	}
	requester, ok := a.Steps.Publisher.(publish.ReviewerRequester)
	if !ok || number <= 0 {
		return "refused"
	}
	err := requester.RequestReviewers(ctx, publish.ReviewerRequest{Number: number, Reviewers: a.Escalation.Reviewers, TeamReviewers: a.Escalation.TeamReviewers})
	var status *publish.HTTPError
	switch {
	case err == nil:
		return "requested"
	case errors.Is(err, publish.ErrNotReviewable):
		return "refused"
	case errors.As(err, &status) && status.Status >= 400 && status.Status < 500 &&
		status.Status != http.StatusTooManyRequests && status.Status != http.StatusRequestTimeout:
		// For example a login that is not a collaborator (422). Retrying
		// would not help; the audit event records the refusal.
		return "refused"
	default:
		return "error"
	}
}

// releaseEscalation is best effort: on failure the claim expires after
// escalationLease and the next review check escalates again.
func (a *InvestigationActivities) releaseEscalation(ctx context.Context, in investigation.Input, claim investigation.Lease) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := a.Store.ReleaseEscalation(ctx, claim); err != nil {
		slog.WarnContext(ctx, "review escalation claim not released", "attempt", in.AttemptID, "error_type", fmt.Sprintf("%T", err))
	}
}

func (a *InvestigationActivities) escalationRecorded(ctx context.Context, in investigation.Input, revision string) (bool, error) {
	var done bool
	err := a.Store.DB.WithWorkspace(ctx, a.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND action=$2
            AND object_type='investigation_attempt' AND object_id=$3 AND object_revision=$4)`,
			a.Store.Workspace, auditActionReviewEscalated, in.AttemptID, revision).Scan(&done)
	})
	return done, err
}
