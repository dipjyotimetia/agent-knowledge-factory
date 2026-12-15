package workflows

import (
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"go.temporal.io/api/serviceerror"
)

func TestTemporalOptions(t *testing.T) {
	_, err := (TemporalConfig{}).Options()
	if err == nil || !strings.Contains(err.Error(), "TEMPORAL_ADDRESS") {
		t.Fatal(err)
	}
	cfg, err := config.Load("", func(key string) string {
		switch key {
		case "TEMPORAL_ADDRESS":
			return "example.invalid:7233"
		case "TEMPORAL_API_KEY":
			return "key"
		case "TEMPORAL_NAMESPACE":
			return "akf"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	opts, err := TemporalFromConfig(cfg.Temporal).Options()
	if err != nil {
		t.Fatal(err)
	}
	if opts.HostPort != "example.invalid:7233" || opts.Namespace != "akf" || opts.Credentials == nil {
		t.Fatalf("options = %+v", opts)
	}
	// SDK metrics and spans flow into the process's OpenTelemetry providers.
	if opts.MetricsHandler == nil || len(opts.Interceptors) != 1 {
		t.Fatalf("metrics handler = %v, interceptors = %d", opts.MetricsHandler, len(opts.Interceptors))
	}
	if _, err := (TemporalConfig{Address: "example.invalid:7233", TLSCert: "cert.pem"}).Options(); err == nil {
		t.Fatal("expected a cert without a key to fail")
	}
}

func TestAlreadyStartedIsIdempotent(t *testing.T) {
	if err := ignoreAlreadyStarted(&serviceerror.WorkflowExecutionAlreadyStarted{}); err != nil {
		t.Fatal(err)
	}
	if err := ignoreAlreadyStarted(errors.New("down")); err == nil {
		t.Fatal("unexpected nil")
	}
}
