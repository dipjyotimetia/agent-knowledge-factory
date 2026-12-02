package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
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
		handle.On("Update", mock.Anything, mock.Anything).Return(nil)
		if err := reconcileSchedule(ctx, sc, opts, false); err != nil {
			t.Fatal(err)
		}
		handle.AssertCalled(t, "Update", mock.Anything, mock.Anything)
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
	t.Setenv("CURATION_INTERVAL", "1m")
	t.Setenv("AKF_PAUSE_INTAKE", "1")
	c, sc := &mocks.Client{}, &mocks.ScheduleClient{}
	curation, retention := &mocks.ScheduleHandle{}, &mocks.ScheduleHandle{}
	c.On("ScheduleClient").Return(sc)
	sc.On("Create", mock.Anything, mock.Anything).Return(nil, serviceerror.NewAlreadyExists("exists"))
	sc.On("GetHandle", mock.Anything, "akf-curation-v2-ws").Return(curation)
	sc.On("GetHandle", mock.Anything, "akf-retention-v2-ws").Return(retention)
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
	if err := ensureCurationSchedule(ctx, c, "q", "ws"); err != nil {
		t.Fatal(err)
	}
	curation.AssertCalled(t, "Pause", mock.Anything, client.SchedulePauseOptions{Note: pauseNote})
	retention.AssertNotCalled(t, "Pause", mock.Anything, mock.Anything)
	retention.AssertCalled(t, "Unpause", mock.Anything, client.ScheduleUnpauseOptions{Note: pauseNote})
}
