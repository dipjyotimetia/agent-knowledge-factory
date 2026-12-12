package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func envOf(env map[string]string) Lookup {
	return func(key string) string { return env[key] }
}

// Unset process settings keep the defaults the binaries used before Load
// read them.
func TestProcessAndTemporalDefaults(t *testing.T) {
	cfg, err := Load("", envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Process
	if p.MetricsAddr != "" || !p.MetricsToken.IsZero() || p.HealthAddr != "" || p.StartupRetryTimeout != 0 ||
		p.WorkerStopTimeout != DefaultWorkerStopTimeout || p.RetentionBatch != 0 || p.SkipBranchRuleset || !p.WebhookSecret.IsZero() {
		t.Fatalf("process defaults %+v", p)
	}
	if cfg.Temporal.Address != "" || cfg.Temporal.TaskQueue != "" || !cfg.Temporal.APIKey.IsZero() {
		t.Fatalf("temporal defaults %+v", cfg.Temporal)
	}
	if cfg.Forge.Timeout != ForgeDefaultTimeout || cfg.Forge.MaxRetries != ForgeDefaultMaxRetries {
		t.Fatalf("forge defaults %+v", cfg.Forge)
	}
}

func TestProcessAndTemporalFromEnvironment(t *testing.T) {
	cfg, err := Load("", envOf(map[string]string{
		"AKF_METRICS_ADDR":           "0.0.0.0:9090",
		"AKF_METRICS_TOKEN":          "scrape-token",
		"AKF_HEALTH_ADDR":            ":8081",
		"AKF_STARTUP_RETRY_TIMEOUT":  "10m",
		"AKF_WORKER_STOP_TIMEOUT":    "8s",
		"AKF_RETENTION_BATCH":        "250",
		"AKF_REQUIRE_BRANCH_RULESET": "0",
		"AKF_DEV":                    "1",
		"GITHUB_WEBHOOK_SECRET":      "hook-secret",
		"TEMPORAL_ADDRESS":           "temporal:7233",
		"TEMPORAL_NAMESPACE":         "akf",
		"TEMPORAL_API_KEY":           "temporal-key",
		"TEMPORAL_TLS_CERT":          "/tls/cert.pem",
		"TEMPORAL_TLS_KEY":           "/tls/key.pem",
		"TEMPORAL_TLS_CA":            "/tls/ca.pem",
		"TEMPORAL_TLS_SERVER_NAME":   "temporal.example",
		"TEMPORAL_TASK_QUEUE":        "curator",
		"AKF_GITHUB_TIMEOUT":         "45s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Process
	if p.MetricsAddr != "0.0.0.0:9090" || p.MetricsToken.Reveal() != "scrape-token" || p.HealthAddr != ":8081" ||
		p.StartupRetryTimeout != 10*time.Minute || p.WorkerStopTimeout != 8*time.Second || p.RetentionBatch != 250 ||
		!p.SkipBranchRuleset || p.WebhookSecret.Reveal() != "hook-secret" {
		t.Fatalf("process %+v", p)
	}
	want := Temporal{Address: "temporal:7233", Namespace: "akf", TLSCert: "/tls/cert.pem", TLSKey: "/tls/key.pem",
		TLSCA: "/tls/ca.pem", ServerName: "temporal.example", TaskQueue: "curator"}
	got := cfg.Temporal
	if got.APIKey.Reveal() != "temporal-key" {
		t.Fatal("temporal api key not read")
	}
	got.APIKey = want.APIKey
	if got != want {
		t.Fatalf("temporal %+v", got)
	}
	if cfg.Forge.Timeout != 45*time.Second {
		t.Fatalf("forge timeout %s", cfg.Forge.Timeout)
	}
	// The secrets never print or encode.
	for name, out := range map[string]string{
		"%v":   fmt.Sprintf("%v", cfg),
		"%+v":  fmt.Sprintf("%+v", cfg.Process),
		"%#v":  fmt.Sprintf("%#v", cfg.Temporal),
		"json": mustJSON(t, cfg),
	} {
		for _, secret := range []string{"scrape-token", "hook-secret", "temporal-key"} {
			if strings.Contains(out, secret) {
				t.Fatalf("%s prints %s", name, secret)
			}
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A malformed process setting fails Load with the message the binary that
// used it printed before, so every process and kfactory command refuses it.
func TestProcessSettingsFailLoad(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"AKF_METRICS_ADDR": "0.0.0.0:9090"}, "telemetry: a scrape address that is not loopback needs AKF_METRICS_TOKEN"},
		{map[string]string{"AKF_METRICS_ADDR": "no-port"}, "AKF_METRICS_ADDR"},
		{map[string]string{"AKF_HEALTH_ADDR": "no-port"}, "AKF_HEALTH_ADDR"},
		{map[string]string{"AKF_STARTUP_RETRY_TIMEOUT": "soon"}, "AKF_STARTUP_RETRY_TIMEOUT must be a duration of 0 or more"},
		{map[string]string{"AKF_STARTUP_RETRY_TIMEOUT": "-1s"}, "AKF_STARTUP_RETRY_TIMEOUT must be a duration of 0 or more"},
		{map[string]string{"AKF_WORKER_STOP_TIMEOUT": "soon"}, `AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h, got "soon"`},
		{map[string]string{"AKF_WORKER_STOP_TIMEOUT": "500ms"}, "AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h"},
		{map[string]string{"AKF_WORKER_STOP_TIMEOUT": "2h"}, "AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h"},
		{map[string]string{"AKF_RETENTION_BATCH": "0"}, "AKF_RETENTION_BATCH must be a positive integer"},
		{map[string]string{"AKF_RETENTION_BATCH": "ten"}, "AKF_RETENTION_BATCH must be a positive integer"},
		{map[string]string{"AKF_REQUIRE_BRANCH_RULESET": "0"}, "AKF_REQUIRE_BRANCH_RULESET=0 is allowed only when AKF_DEV is on"},
		{map[string]string{"TEMPORAL_TLS_CERT": "/tls/cert.pem"}, "TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together"},
		{map[string]string{"AKF_GITHUB_TIMEOUT": "30"}, "AKF_GITHUB_TIMEOUT must be a positive duration"},
	} {
		_, err := Load("", envOf(tc.env))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.env, err, tc.want)
		}
	}
}

func TestProcessSettingsAcceptedEdges(t *testing.T) {
	for _, env := range []map[string]string{
		{"AKF_METRICS_ADDR": "127.0.0.1:9090"},
		{"AKF_METRICS_ADDR": "localhost:9090"},
		{"AKF_METRICS_ADDR": "[::1]:9090"},
		{"AKF_WORKER_STOP_TIMEOUT": "1s"},
		{"AKF_WORKER_STOP_TIMEOUT": "1h"},
		{"AKF_STARTUP_RETRY_TIMEOUT": "0"},
		{"AKF_REQUIRE_BRANCH_RULESET": "1"},
		// Only 0 turns the ruleset check off; any other value keeps it on.
		{"AKF_REQUIRE_BRANCH_RULESET": "false"},
	} {
		cfg, err := Load("", envOf(env))
		if err != nil {
			t.Errorf("%v: %v", env, err)
			continue
		}
		if cfg.Process.SkipBranchRuleset {
			t.Errorf("%v skips the ruleset check", env)
		}
	}
	// A whitespace-only token is no token, as for every other secret.
	if _, err := Load("", envOf(map[string]string{"AKF_METRICS_ADDR": "0.0.0.0:9090", "AKF_METRICS_TOKEN": "  "})); err == nil {
		t.Fatal("a blank token opened a public scrape address")
	}
}
