package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
	"go.yaml.in/yaml/v3"
)

// envOf is a fake process environment for run and the helpers it calls.
func envOf(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

func TestWorkerHelpers(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if _, err := agenticFromConfig(config.Config{}, investigation.Store{}, log, envOf(nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := agenticFromConfig(config.Config{}, investigation.Store{}, log, envOf(map[string]string{"AKF_MODEL_API_KEY": "present"})); err != nil {
		t.Fatal(err)
	}
	enabled := config.Config{Curation: config.Curation{Model: &config.ModelConfig{Enabled: true}}}
	if _, err := agenticFromConfig(enabled, investigation.Store{}, log, envOf(nil)); err == nil {
		t.Fatal("enabled model without a key")
	}
	agentic, err := agenticFromConfig(enabled, investigation.Store{}, log, envOf(map[string]string{"AKF_MODEL_API_KEY": "present", "AKF_MODEL_NAME": "fixture-model"}))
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

	if _, _, err := rankedIndex(config.Config{}, nil, envOf(nil)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rankedIndex(config.Config{}, nil, envOf(map[string]string{"SEARCH_MODE": "not-a-mode"})); err == nil {
		t.Fatal("bad search mode")
	}

	c := &mocks.Client{}
	lazy, err := client.NewLazyClient(client.Options{HostPort: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lazy.Close)
	_ = buildWorker(lazy, "q", config.DefaultWorkerStopTimeout)
	if every, ok := sourcesInterval(config.Config{}, &sources.Syncer{}); ok {
		t.Fatalf("a sources job every %s with no source configured", every)
	}

	ready := workerReady((&cliutil.Supervisor{}).Ready, pingFunc(func(context.Context) error { return errors.New("down") }), c)
	if err := ready(context.Background()); err == nil || err.Error() != "down" {
		t.Fatal(err)
	}
	c.On("CheckHealth", mock.Anything, mock.Anything).Return(&client.CheckHealthResponse{}, nil)
	ready = workerReady((&cliutil.Supervisor{}).Ready, pingFunc(func(context.Context) error { return nil }), c)
	if err := ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pollInvestigations(ctx, log, workflows.AttemptStarter{})
	pollPublications(ctx, log, nil)
	enqueueReconciliation(ctx, log, nil, rulesetPolicy{})
}

func TestPublicationLogSkipsHeldAndCanceled(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	notePublication(log, nil)
	notePublication(log, publication.ErrHeld)
	notePublication(log, context.Canceled)
	notePublication(log, errors.New("boom"))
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
	stop := workerOptions(config.DefaultWorkerStopTimeout).WorkerStopTimeout + loopStopTimeout + otelFlushTimeout
	if stop+10*time.Second > grace {
		t.Fatalf("worker shutdown budget %s does not end 10s before the %s grace period", stop, grace)
	}
}
