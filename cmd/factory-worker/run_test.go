package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// keepDefaultLogger restores the slog default that run replaces.
func keepDefaultLogger(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
}

// A malformed process setting stops the worker at config load, with the
// message on the stderr run was given, without touching the real environment.
func TestRunRefusesBadProcessSettings(t *testing.T) {
	keepDefaultLogger(t)
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"worker stop timeout": {
			map[string]string{"TEMPORAL_ADDRESS": "127.0.0.1:1", "AKF_WORKER_STOP_TIMEOUT": "soon"},
			`AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h, got "soon"`,
		},
		"startup retry": {
			map[string]string{"TEMPORAL_ADDRESS": "127.0.0.1:1", "AKF_STARTUP_RETRY_TIMEOUT": "-1s"},
			"AKF_STARTUP_RETRY_TIMEOUT must be a duration of 0 or more",
		},
		"public metrics address without a token": {
			map[string]string{"TEMPORAL_ADDRESS": "127.0.0.1:1", "AKF_METRICS_ADDR": "0.0.0.0:9090"},
			"a scrape address that is not loopback needs AKF_METRICS_TOKEN",
		},
		"ruleset opt-out outside dev": {
			map[string]string{"TEMPORAL_ADDRESS": "127.0.0.1:1", "AKF_REQUIRE_BRANCH_RULESET": "0"},
			"AKF_REQUIRE_BRANCH_RULESET=0 is allowed only when AKF_DEV is on",
		},
		// An idle worker (no Temporal) still validates its configuration.
		"idle worker retention batch": {
			map[string]string{"AKF_RETENTION_BATCH": "ten"},
			"AKF_RETENTION_BATCH must be a positive integer",
		},
		"retrieval profile runs no worker": {
			map[string]string{"AKF_PROFILE": "retrieval"},
			"the retrieval profile runs no worker",
		},
		// The factory profile needs Temporal: its worker must not idle.
		"factory profile without temporal": {
			map[string]string{"AKF_PROFILE": "factory"},
			"needs TEMPORAL_ADDRESS",
		},
	} {
		var stderr bytes.Buffer
		err := run(t.Context(), nil, envOf(tc.env), &stderr)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if log := stderr.String(); !strings.Contains(log, "msg=config") || !strings.Contains(log, "AKF_") {
			t.Fatalf("%s: stderr = %q", name, log)
		}
	}
}

// Without TEMPORAL_ADDRESS the worker idles until its context ends, and
// --check only logs the version.
func TestRunIdlesUntilItsContextEnds(t *testing.T) {
	keepDefaultLogger(t)
	var stderr bytes.Buffer
	if err := run(t.Context(), []string{"--check"}, envOf(nil), &stderr); err != nil || !strings.Contains(stderr.String(), "version=") {
		t.Fatalf("--check: %v, %q", err, stderr.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	stderr.Reset()
	go func() { done <- run(ctx, nil, envOf(map[string]string{"AKF_LOG_FORMAT": "json"}), &stderr) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle worker did not stop with its context")
	}
	if !strings.Contains(stderr.String(), `"msg":"TEMPORAL_ADDRESS is unset; worker is idle"`) {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

// A misspelled flag must not start a worker.
func TestRunRefusesUnknownArguments(t *testing.T) {
	keepDefaultLogger(t)
	for _, args := range [][]string{{"--chekc"}, {"check"}} {
		var stderr bytes.Buffer
		if err := run(t.Context(), args, envOf(nil), &stderr); err == nil || strings.Contains(stderr.String(), "worker is idle") {
			t.Fatalf("%v: err = %v, stderr = %q", args, err, stderr.String())
		}
	}
	for _, args := range [][]string{{"--help"}, {"-version"}} {
		var stderr bytes.Buffer
		if err := run(t.Context(), args, envOf(nil), &stderr); err != nil || strings.Contains(stderr.String(), "worker is idle") {
			t.Fatalf("%v: err = %v, stderr = %q", args, err, stderr.String())
		}
	}
}
