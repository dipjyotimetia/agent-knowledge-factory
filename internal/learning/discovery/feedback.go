package discovery

import (
	"context"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/jackc/pgx/v5"
)

// FeedbackDetectorName is the checkpoint name of the feedback stream. It is a
// second cursor of the same detector, not a second mechanism: signals go
// through applyGroup, so candidates, thresholds, quota, dismissal and the gap
// outbox are the ones experience signals use.
const FeedbackDetectorName = "feedback"

// scanFeedback reads classified feedback after its checkpoint and attaches the
// signals of every detector to the shared candidates. A page is one
// transaction with its checkpoint, so a restart repeats at most one page and a
// repeated page attaches nothing, because a signal is unique per feedback ID
// and signature. Failure to classify never reaches here: queued and unknown
// feedback is not learnable, so it simply waits for a person.
func (s *Service) scanFeedback(ctx context.Context, now time.Time, res *ScanResult) error {
	window := now.Add(-s.Settings.Window)
	for range MaxPagesPerScan {
		var cp Checkpoint
		err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			cp, err = s.loadNamedCheckpoint(ctx, tx, FeedbackDetectorName, false)
			return err
		})
		if err != nil {
			return fmt.Errorf("load feedback checkpoint: %w", err)
		}
		facts, next, err := s.Feedback.NextFacts(ctx, cp.Cursor, 100)
		if err != nil {
			return fmt.Errorf("read feedback: %w", err)
		}
		if sameCursor(next, cp.Cursor) {
			return nil
		}
		var signals []learning.Signal
		skipped := 0
		for _, f := range facts {
			for _, sig := range learning.DetectAll(s.Detectors, learning.FeedbackRun(f)) {
				if sig.OccurredAt.Before(window) {
					skipped++
					continue
				}
				signals = append(signals, sig)
			}
		}
		// page is merged into res only after the transaction commits.
		var page ScanResult
		err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
			page = ScanResult{}
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-scan:"+s.WorkspaceID); err != nil {
				return err
			}
			current, err := s.loadNamedCheckpoint(ctx, tx, FeedbackDetectorName, true)
			if err != nil {
				return err
			}
			if !sameCursor(current.Cursor, cp.Cursor) {
				return ErrStaleCheckpoint
			}
			touched := map[string]struct{}{}
			for _, g := range learning.GroupBySignature(signals) {
				touched[g.Signature] = struct{}{}
				out, err := s.applyGroup(ctx, tx, g, now)
				if err != nil {
					return err
				}
				page.SignalsAttached += out.attached
				if out.created {
					page.CandidatesCreated++
					current.Counters["candidates_created"]++
				}
				if out.eligible {
					page.BecameEligible++
					current.Counters["candidates_eligible"]++
				}
				current.Counters["feedback_signals_attached"] += int64(out.attached)
			}
			page.CandidatesTouched += len(touched)
			current.Counters["feedback_out_of_window"] += int64(skipped)
			current.Cursor = next
			current.Scans++
			current.EventsScanned += int64(len(facts))
			if s.BeforeCommit != nil {
				if err := s.BeforeCommit(); err != nil {
					return err
				}
			}
			return s.saveNamedCheckpoint(ctx, tx, FeedbackDetectorName, current, now)
		})
		if err != nil {
			return err
		}
		res.add(page)
	}
	res.More = true
	return nil
}
