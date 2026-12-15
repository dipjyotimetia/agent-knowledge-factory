package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/mocks"
)

func TestReconcileSchedule(t *testing.T) {
	ctx := context.Background()
	opts := client.ScheduleOptions{
		ID:   "curation",
		Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Minute}}},
		Action: &client.ScheduleWorkflowAction{
			ID: "curation", Workflow: "Drain", TaskQueue: "q",
		},
	}
	same := &client.ScheduleDescription{Schedule: client.Schedule{
		Spec:   &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Minute}}},
		Action: &client.ScheduleWorkflowAction{Workflow: "Drain", TaskQueue: "q"},
		State:  &client.ScheduleState{},
	}}

	t.Run("create", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(handle, nil)
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("curation"))
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		handle.On("Describe", mock.Anything).Return(same, nil)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
		handle.AssertNotCalled(t, "Update", mock.Anything, mock.Anything)
		handle.AssertNotCalled(t, "Unpause", mock.Anything, mock.Anything)
	})
	t.Run("interval change", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("curation"))
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		described := *same
		described.Schedule.Spec = &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 2 * time.Minute}}}
		handle.On("Describe", mock.Anything).Return(&described, nil)
		var update *client.ScheduleUpdate
		handle.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			update = runDoUpdate(t, args, described)
		}).Return(nil)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
		handle.AssertCalled(t, "Update", mock.Anything, mock.Anything)
		if update == nil || update.Schedule.Spec.Intervals[0].Every != time.Minute {
			t.Fatalf("update = %+v", update)
		}
	})
	// An interval change on a schedule an operator paused keeps the pause
	// and its note, and sends a non-nil State: the SDK dereferences it.
	t.Run("interval change keeps operator pause", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("curation"))
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		described := *same
		described.Schedule.Spec = &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 2 * time.Minute}}}
		described.Schedule.State = &client.ScheduleState{Paused: true, Note: "operator hold"}
		described.Schedule.Policy = &client.SchedulePolicies{PauseOnFailure: true}
		handle.On("Describe", mock.Anything).Return(&described, nil)
		var update *client.ScheduleUpdate
		handle.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			update = runDoUpdate(t, args, described)
		}).Return(nil)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
		handle.AssertNotCalled(t, "Unpause", mock.Anything, mock.Anything)
		if update == nil || update.Schedule == nil {
			t.Fatal("DoUpdate did not run")
		}
		got := update.Schedule
		if got.State == nil || !got.State.Paused || got.State.Note != "operator hold" {
			t.Fatalf("state = %+v", got.State)
		}
		if got.Policy == nil || !got.Policy.PauseOnFailure || got.Policy.Overlap != opts.Overlap {
			t.Fatalf("policy = %+v", got.Policy)
		}
		if got.Spec == nil || got.Spec.Intervals[0].Every != time.Minute || got.Action != opts.Action {
			t.Fatalf("spec or action not updated: %+v", got)
		}
		if described.Schedule.Spec.Intervals[0].Every != 2*time.Minute {
			t.Fatal("the described schedule was modified in place")
		}
	})
	// A description without State or Policy still yields both: the SDK's
	// convertToPBSchedule reads them without a nil check.
	t.Run("update fills nil state and policy", func(t *testing.T) {
		got := updatedSchedule(client.Schedule{}, opts)
		if got.State == nil || got.Policy == nil || got.Spec == nil {
			t.Fatalf("schedule = %+v", got)
		}
	})
	t.Run("pause", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("curation"))
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		handle.On("Describe", mock.Anything).Return(same, nil)
		handle.On("Pause", mock.Anything, client.SchedulePauseOptions{Note: pauseNote}).Return(nil)
		if err := reconcileSchedule(ctx, sc, opts, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("operator pause stays", func(t *testing.T) {
		sc, handle := &mocks.ScheduleClient{}, &mocks.ScheduleHandle{}
		sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("curation"))
		sc.On("GetHandle", mock.Anything, "curation").Return(handle)
		described := *same
		described.Schedule.State = &client.ScheduleState{Paused: true, Note: "operator hold"}
		handle.On("Describe", mock.Anything).Return(&described, nil)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
		handle.AssertNotCalled(t, "Unpause", mock.Anything, mock.Anything)
	})
}

// AKF_PAUSE_INTAKE pauses the existing curation drain schedule, and never
// pauses retention, which clears expired source bodies. A retention schedule
// the intake flag paused earlier is resumed.
func TestPauseIntakePausesCurationNotRetention(t *testing.T) {
	ctx := context.Background()
	c, sc := &mocks.Client{}, &mocks.ScheduleClient{}
	curation, retention := &mocks.ScheduleHandle{}, &mocks.ScheduleHandle{}
	c.On("ScheduleClient").Return(sc)
	sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("exists"))
	sc.On("GetHandle", mock.Anything, "akf-curation-ws").Return(curation)
	sc.On("GetHandle", mock.Anything, "akf-retention-ws").Return(retention)
	curation.On("Describe", mock.Anything).Return(&client.ScheduleDescription{Schedule: client.Schedule{
		Spec:  &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Minute}}},
		State: &client.ScheduleState{},
	}}, nil)
	curation.On("Update", mock.Anything, mock.Anything).Return(nil)
	retention.On("Update", mock.Anything, mock.Anything).Return(nil)
	curation.On("Pause", mock.Anything, client.SchedulePauseOptions{Note: pauseNote}).Return(nil)
	retention.On("Describe", mock.Anything).Return(&client.ScheduleDescription{Schedule: client.Schedule{
		Spec:  &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 24 * time.Hour}}},
		State: &client.ScheduleState{Paused: true, Note: pauseNote},
	}}, nil)
	retention.On("Unpause", mock.Anything, client.ScheduleUnpauseOptions{Note: pauseNote}).Return(nil)
	if err := ensureCurationSchedule(ctx, c, "q", "ws", time.Minute, true); err != nil {
		t.Fatal(err)
	}
	curation.AssertCalled(t, "Pause", mock.Anything, client.SchedulePauseOptions{Note: pauseNote})
	retention.AssertNotCalled(t, "Pause", mock.Anything, mock.Anything)
	retention.AssertCalled(t, "Unpause", mock.Anything, client.ScheduleUnpauseOptions{Note: pauseNote})
}

// runDoUpdate runs the DoUpdate callback a mocked Update received against
// the described schedule, as the SDK does.
func runDoUpdate(t *testing.T, args mock.Arguments, described client.ScheduleDescription) *client.ScheduleUpdate {
	t.Helper()
	opts, ok := args.Get(1).(client.ScheduleUpdateOptions)
	if !ok || opts.DoUpdate == nil {
		t.Fatalf("update options = %#v", args.Get(1))
	}
	update, err := opts.DoUpdate(client.ScheduleUpdateInput{Description: described})
	if err != nil {
		t.Fatal(err)
	}
	return update
}

// A change of the workflow arguments or of the overlap policy updates the
// schedule; the same arguments, encoded as Describe returns them, do not.
func TestScheduleChangedArgsAndOverlap(t *testing.T) {
	type input struct {
		WorkspaceID string
		BatchSize   int
	}
	want := client.ScheduleOptions{
		ID: "reembed", Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP,
		Spec:   client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}}},
		Action: &client.ScheduleWorkflowAction{Workflow: "Reembed", TaskQueue: "q", Args: []any{input{WorkspaceID: "ws", BatchSize: 64}}},
	}
	described := func(arg any, overlap enums.ScheduleOverlapPolicy) *client.ScheduleDescription {
		payload, err := converter.GetDefaultDataConverter().ToPayload(arg)
		if err != nil {
			t.Fatal(err)
		}
		return &client.ScheduleDescription{Schedule: client.Schedule{
			Spec:   &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: time.Hour}}},
			Action: &client.ScheduleWorkflowAction{Workflow: "Reembed", TaskQueue: "q", Args: []any{payload}},
			Policy: &client.SchedulePolicies{Overlap: overlap},
		}}
	}
	skip := enums.SCHEDULE_OVERLAP_POLICY_SKIP
	if scheduleChanged(described(input{WorkspaceID: "ws", BatchSize: 64}, skip), want) {
		t.Fatal("identical schedule reported as changed")
	}
	if !scheduleChanged(described(input{WorkspaceID: "ws", BatchSize: 32}, skip), want) {
		t.Fatal("changed batch size not detected")
	}
	if !scheduleChanged(described(input{WorkspaceID: "ws", BatchSize: 64}, enums.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL), want) {
		t.Fatal("changed overlap policy not detected")
	}
	noArgs := described(input{}, skip)
	noArgs.Schedule.Action.(*client.ScheduleWorkflowAction).Args = nil
	if !scheduleChanged(noArgs, want) {
		t.Fatal("missing arguments not detected")
	}
}
