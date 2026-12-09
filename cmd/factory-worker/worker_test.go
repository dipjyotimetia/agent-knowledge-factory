package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
	"go.yaml.in/yaml/v3"
)

func TestWorkerHelpers(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if _, err := agenticFromConfig(config.Config{}, investigation.Store{}, log); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AKF_MODEL_API_KEY", "present")
	if _, err := agenticFromConfig(config.Config{}, investigation.Store{}, log); err != nil {
		t.Fatal(err)
	}
	enabled := config.Config{Curation: config.Curation{Model: &config.ModelConfig{Enabled: true}}}
	t.Setenv("AKF_MODEL_API_KEY", "")
	if _, err := agenticFromConfig(enabled, investigation.Store{}, log); err == nil {
		t.Fatal("enabled model without a key")
	}
	t.Setenv("AKF_MODEL_API_KEY", "present")
	t.Setenv("AKF_MODEL_NAME", "fixture-model")
	agentic, err := agenticFromConfig(enabled, investigation.Store{}, log)
	if err != nil || agentic.Provider == nil {
		t.Fatal(err)
	}
	got := feedbackDiscovery(nil, config.Config{Feedback: config.Feedback{ModelClassifier: true}}, agentic)
	if got.Model == nil {
		t.Fatal("model classifier was not connected")
	}
	plain := feedbackDiscovery(nil, config.Config{}, &workflows.Agentic{})
	if plain.Model != nil {
		t.Fatal("a disabled model was connected")
	}
	_ = feedback.Discovery{}

	if _, _, err := rankedIndex(config.Config{}, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SEARCH_MODE", "not-a-mode")
	if _, _, err := rankedIndex(config.Config{}, nil); err == nil {
		t.Fatal("bad search mode")
	}
	t.Setenv("SEARCH_MODE", "")

	c := &mocks.Client{}
	sc := &mocks.ScheduleClient{}
	handle := &mocks.ScheduleHandle{}
	c.On("ScheduleClient").Return(sc)
	sc.On("Create", mock.Anything, mock.Anything).Return(handle, nil)
	sc.On("GetHandle", mock.Anything, mock.Anything).Return(handle)
	if err := ensureCurationSchedule(context.Background(), c, "q", "banking-demo", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	handle.On("Pause", mock.Anything, mock.Anything).Return(nil)
	if err := ensureCurationSchedule(context.Background(), c, "q", "banking-demo", time.Minute, true); err != nil {
		t.Fatal(err)
	}

	lazy, err := client.NewLazyClient(client.Options{HostPort: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lazy.Close)
	w := buildWorker(lazy, "q", defaultWorkerStopTimeout)
	if opts, err := registerSources(context.Background(), log, w, "q", config.Config{}, nil, nil); err != nil || opts != nil {
		t.Fatal(opts, err)
	}

	ready := workerReady(pingFunc(func(context.Context) error { return errors.New("down") }), c)
	if err := ready(context.Background()); err == nil || err.Error() != "down" {
		t.Fatal(err)
	}
	c.On("CheckHealth", mock.Anything, mock.Anything).Return(&client.CheckHealthResponse{}, nil)
	ready = workerReady(pingFunc(func(context.Context) error { return nil }), c)
	if err := ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pollInvestigations(ctx, log, workflows.AttemptStarter{})
	pollPublications(ctx, log, nil)
	enqueueReconciliation(ctx, log, nil, false)
}

func TestPublicationLogSkipsHeldAndCanceled(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	notePublication(log, nil)
	notePublication(log, publication.ErrHeld)
	notePublication(log, context.Canceled)
	notePublication(log, errors.New("boom"))
}

func TestCurationScheduleReportsACreateError(t *testing.T) {
	c := &mocks.Client{}
	sc := &mocks.ScheduleClient{}
	c.On("ScheduleClient").Return(sc)
	sc.On("Create", mock.Anything, mock.Anything).Return(nil, errors.New("temporal down"))
	if err := ensureCurationSchedule(context.Background(), c, "q", "banking-demo", time.Minute, false); err == nil {
		t.Fatal("create error was ignored")
	}
}

// A failed curation schedule does not skip the retention schedule, which
// clears expired source bodies; the error names the one that failed.
func TestCurationScheduleFailureStillReconcilesRetention(t *testing.T) {
	c, sc := &mocks.Client{}, &mocks.ScheduleClient{}
	retention := &mocks.ScheduleHandle{}
	c.On("ScheduleClient").Return(sc)
	sc.On("Create", mock.Anything, mock.MatchedBy(func(o client.ScheduleOptions) bool { return o.ID == "akf-curation-ws" })).Return(nil, errors.New("temporal down"))
	sc.On("Create", mock.Anything, mock.MatchedBy(func(o client.ScheduleOptions) bool { return o.ID == "akf-retention-ws" })).Return(retention, nil)
	sc.On("GetHandle", mock.Anything, "akf-retention-ws").Return(retention)
	err := ensureCurationSchedule(context.Background(), c, "q", "ws", time.Minute, false)
	if err == nil || !strings.Contains(err.Error(), "curation schedule") || strings.Contains(err.Error(), "retention schedule") {
		t.Fatalf("err = %v", err)
	}
	sc.AssertCalled(t, "Create", mock.Anything, mock.MatchedBy(func(o client.ScheduleOptions) bool { return o.ID == "akf-retention-ws" }))
}

// Background loops are joined before the database and the Temporal client
// close; a loop that does not stop is abandoned after the timeout.
func TestWaitLoops(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	var loops sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	stopped := false
	loops.Go(func() {
		<-ctx.Done()
		stopped = true
	})
	cancel()
	waitLoops(log, &loops, time.Second)
	if !stopped {
		t.Fatal("waitLoops returned before the loop stopped")
	}
	var stuck sync.WaitGroup
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stuck.Go(func() { <-block })
	start := time.Now()
	waitLoops(log, &stuck, 20*time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatal("waitLoops did not time out")
	}
}

type pingFunc func(context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

// SIGTERM lets in-flight activities finish inside the Helm chart's 120s
// termination grace period.
// The worker drains in-flight activities on SIGTERM for its stop timeout.
// Kubernetes kills the pod at the chart's termination grace period, so the
// drain has to end before it, with room for the process to exit.
func TestWorkerDrainsActivitiesWithinTheGracePeriod(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deployments", "helm", "akf", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Worker struct {
			Grace int `yaml:"terminationGracePeriodSeconds"`
		} `yaml:"worker"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	grace := time.Duration(values.Worker.Grace) * time.Second
	// The whole shutdown (activities, background loops, telemetry flush)
	// must end at least 10s before the kubelet sends SIGKILL.
	stop := workerOptions(defaultWorkerStopTimeout).WorkerStopTimeout + loopStopTimeout + otelFlushTimeout
	if stop+10*time.Second > grace {
		t.Fatalf("worker shutdown budget %s does not end 10s before the %s grace period", stop, grace)
	}
}

func TestWorkerStopTimeoutFromEnv(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": defaultWorkerStopTimeout, "8s": 8 * time.Second, "1h": time.Hour} {
		got, err := workerStopTimeout(func(string) string { return raw })
		if err != nil || got != want {
			t.Fatalf("%q: got %s, %v; want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{"soon", "0s", "500ms", "2h", "-5s"} {
		if _, err := workerStopTimeout(func(string) string { return raw }); err == nil {
			t.Fatalf("%q was accepted", raw)
		}
	}
}
