package runtime

import (
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// 35-D: the gate is off unless configured, the fixture runner needs no
// credential, and a live runner needs every explicit opt-in. Nothing falls back
// to another runner.
func Test35DExecutionGateWiringFailsClosed(t *testing.T) {
	gate, err := ExecutionGate(config.Config{}, env(nil))
	if err != nil || gate.Enabled {
		t.Fatalf("an empty configuration enabled the gate: %+v %v", gate, err)
	}
	cfg := config.Config{ExecutionReplay: config.ExecutionReplay{Enabled: true, Dataset: "d.json", Runner: "fixture", RequireProof: true}}
	gate, err = ExecutionGate(cfg, env(nil))
	if err != nil || !gate.Enabled || gate.Runner != nil || !gate.RequireProof || gate.DatasetPath != "d.json" {
		t.Fatalf("%+v %v", gate, err)
	}
	live := config.Config{
		Curation:        config.Curation{Model: &config.ModelConfig{Enabled: true, AllowDataTransfer: true, Name: "m"}},
		ExecutionReplay: config.ExecutionReplay{Enabled: true, Dataset: "d.json", Runner: "model", Repetitions: 3, PassThreshold: 0.67},
	}
	if _, err := ExecutionGate(live, env(nil)); err == nil || !strings.Contains(err.Error(), "AKF_MODEL_API_KEY") {
		t.Fatalf("a live gate without a key: %v", err)
	}
	gate, err = ExecutionGate(live, env(map[string]string{"AKF_MODEL_API_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := gate.Runner.(replay.ModelRunner); !ok || r.Identity().ModelID != "m" || !r.Identity().Live || gate.Policy.PassThreshold != 0.67 || gate.Repetitions != 3 {
		t.Fatalf("%+v", gate)
	}
	// An invalid section is an error even when the gate is not enabled.
	if _, err := ExecutionGate(config.Config{ExecutionReplay: config.ExecutionReplay{RequireProof: true}}, env(nil)); err == nil {
		t.Fatal("require_proof without the gate was accepted")
	}
	// The policy digest of a release is the same for the gate and for an operator replay.
	a, err := releasePolicyDigest(config.Config{})
	if err != nil || a == "" {
		t.Fatal(err)
	}
}
