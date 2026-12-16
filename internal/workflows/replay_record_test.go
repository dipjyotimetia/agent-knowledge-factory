package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/encoding/protojson"
)

// TestRecordReplayHistories regenerates testdata/histories. It runs only
// with AKF_RECORD_HISTORIES=1 and TEMPORAL_ADDRESS pointing at a throwaway
// server (temporal server start-dev). The activities are stubs registered
// under the real activity names, so the recording needs no database, forge
// or provider, and every input is synthetic: a history holds no source,
// proposal or tree content.
//
// Record a new history, never overwrite an old one, when a workflow changes:
// the old histories stand for executions still running on the previous code,
// and TestReplayRecordedHistories replays all of them. See
// testdata/histories/README.md.
func TestRecordReplayHistories(t *testing.T) {
	if os.Getenv("AKF_RECORD_HISTORIES") != "1" {
		t.Skip("set AKF_RECORD_HISTORIES=1 and TEMPORAL_ADDRESS to record histories")
	}
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		t.Fatal("TEMPORAL_ADDRESS is unset")
	}
	out := filepath.Join("testdata", "histories")
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	c, err := client.Dial(client.Options{HostPort: address, Identity: "akf-history-recorder"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	queue := fmt.Sprintf("akf-replay-%d", time.Now().UnixNano())
	stubs := newRecordStubs()
	w := worker.New(c, queue, worker.Options{Identity: "akf-history-recorder"})
	for _, fn := range replayWorkflows() {
		w.RegisterWorkflow(fn)
	}
	w.RegisterActivity(&recordInvestigationActivities{stubs})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	in := func(attempt string) investigation.Input {
		return investigation.Input{WorkspaceID: "ws-replay", GapID: "gap-" + attempt, AttemptID: attempt + "-" + suffix,
			BaseReleaseID: "release-1", PolicyVersion: "policy-1"}
	}
	start := func(name string, fn, arg any) client.WorkflowRun {
		t.Helper()
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "replay-" + name + "-" + suffix, TaskQueue: queue}, fn, arg)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	save := func(name string, run client.WorkflowRun) {
		t.Helper()
		// Get follows continue-as-new and moves GetRunID to the last run, so
		// the first run, the one that continued, is read before it.
		runID := run.GetRunID()
		_ = run.Get(ctx, nil) // a failed, cancelled or continued run is a valid history too
		writeHistory(ctx, t, c, run.GetID(), runID, filepath.Join(out, name+".json"))
	}
	signal := func(run client.WorkflowRun, name string, arg any) {
		t.Helper()
		if err := c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), name, arg); err != nil {
			t.Fatal(err)
		}
	}
	waitChecks := func(attempt string, n int) {
		t.Helper()
		for stubs.checks(attempt) < n {
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(50 * time.Millisecond)
		}
		// Let the workflow task that follows the check reach the timer.
		time.Sleep(300 * time.Millisecond)
	}

	// Investigation: prepare, open, an escalated review, a reviewer's
	// rejection signal and a resume that completes it.
	{
		run := start("investigate-review", InvestigateGapWorkflow, InvestigationRun{Input: in("review")})
		waitChecks("review", 1)
		signal(run, SignalAttemptReview, true)
		waitChecks("review", 2)
		signal(run, SignalResume, true)
		save("investigate-review-completed", run)
	}
	{
		run := start("investigate-noaction", InvestigateGapWorkflow, InvestigationRun{Input: in("noaction")})
		save("investigate-not-actionable", run)
	}
	{
		run := start("investigate-invalid", InvestigateGapWorkflow, InvestigationRun{Input: in("invalid")})
		save("investigate-prepare-validation-failure", run)
	}
	{
		run := start("investigate-outage", InvestigateGapWorkflow, InvestigationRun{Input: in("outage")})
		save("investigate-open-transient-failure", run)
	}
	{
		run := start("investigate-refused", InvestigateGapWorkflow, InvestigationRun{Input: in("refused"), ReviewOnly: true})
		save("investigate-review-check-refused", run)
	}
	{
		run := start("investigate-cancel", InvestigateGapWorkflow, InvestigationRun{Input: in("cancel"), ReviewOnly: true})
		waitChecks("cancel", 1)
		if err := c.CancelWorkflow(ctx, run.GetID(), run.GetRunID()); err != nil {
			t.Fatal(err)
		}
		save("investigate-cancelled-in-review", run)
	}
	{
		// 48 checks, each woken by a resume, then continue-as-new.
		run := start("investigate-can", InvestigateGapWorkflow, InvestigationRun{Input: in("long"), ReviewOnly: true})
		for i := 1; i <= 48; i++ {
			waitChecks("long", i)
			signal(run, SignalResume, true)
		}
		save("investigate-review-continue-as-new", run)
	}
}

func writeHistory(ctx context.Context, t *testing.T, c client.Client, id, runID, path string) {
	t.Helper()
	iter := c.GetWorkflowHistory(ctx, id, runID, false, 0)
	history := &historypb.History{}
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			t.Fatal(err)
		}
		// The sticky queue is named after the recording host. Replay does
		// not read it, so it is replaced to keep the host out of Git.
		if tq := event.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue(); tq.GetKind() == enums.TASK_QUEUE_KIND_STICKY {
			tq.Name = "akf-history-recorder-sticky"
		}
		history.Events = append(history.Events, event)
	}
	raw, err := protojson.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	// protojson varies its whitespace on purpose; re-indent so a
	// re-recording diffs cleanly.
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	pretty.WriteByte('\n')
	if err := os.WriteFile(path, pretty.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// recordStubs is the shared state of the stub activities: how many review
// checks each attempt has made.
type recordStubs struct {
	mu     sync.Mutex
	review map[string]int
}

func newRecordStubs() *recordStubs { return &recordStubs{review: map[string]int{}} }

func (s *recordStubs) checks(attempt string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.review[attempt]
}

// attemptKind is the scenario prefix of a recorded attempt ID.
func attemptKind(in investigation.Input) string {
	for i := range in.AttemptID {
		if in.AttemptID[i] == '-' {
			return in.AttemptID[:i]
		}
	}
	return in.AttemptID
}

// The stub types carry the activity method names the workflows call; the
// SDK registers an activity method under its name alone.
type recordInvestigationActivities struct{ s *recordStubs }

func (a *recordInvestigationActivities) PrepareInvestigation(_ context.Context, in investigation.Input) (bool, error) {
	switch attemptKind(in) {
	case "noaction":
		return false, nil
	case "invalid":
		return false, temporal.NewNonRetryableApplicationError("proposal rejected", "validation", nil)
	}
	return true, nil
}

func (a *recordInvestigationActivities) OpenInvestigation(_ context.Context, in investigation.Input) error {
	if attemptKind(in) == "outage" {
		return temporal.NewNonRetryableApplicationError("forge unavailable", "forge-unavailable", nil)
	}
	return nil
}

var recordReviewAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func (a *recordInvestigationActivities) CheckInvestigationReview(_ context.Context, in investigation.Input, _ bool) (ReviewState, error) {
	kind := attemptKind(in)
	a.s.mu.Lock()
	a.s.review[kind]++
	n := a.s.review[kind]
	a.s.mu.Unlock()
	switch kind {
	case "refused":
		return ReviewState{}, temporal.NewNonRetryableApplicationError("identity mismatch", "identity", nil)
	case "review":
		if n >= 3 {
			return ReviewState{State: investigation.StateCompleted, ReviewAt: recordReviewAt}, nil
		}
		return ReviewState{State: investigation.StateReview, ReviewAt: recordReviewAt, EscalateDue: n == 1}, nil
	}
	if kind == "long" && n > 48 {
		// The run after continue-as-new finds the review done.
		return ReviewState{State: investigation.StateCompleted, ReviewAt: recordReviewAt}, nil
	}
	return ReviewState{State: investigation.StateReview, ReviewAt: recordReviewAt}, nil
}

func (a *recordInvestigationActivities) EscalateInvestigationReview(context.Context, investigation.Input, time.Time) error {
	return nil
}

func (a *recordInvestigationActivities) CancelInvestigation(context.Context, investigation.Input) error {
	return nil
}

func (a *recordInvestigationActivities) FailInvestigation(context.Context, investigation.Input) error {
	return nil
}

func (a *recordInvestigationActivities) FailInvestigationTransient(context.Context, investigation.Input) error {
	return nil
}
