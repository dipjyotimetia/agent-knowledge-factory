package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
)

// Process holds the settings of factoryd and factory-worker that are set only
// in the environment: listeners, start-up and stop bounds, the retention
// batch, the branch ruleset requirement and the webhook secret. Load reads and
// validates them, so a malformed value fails every process and every kfactory
// command that loads the configuration, not only the binary that uses it.
type Process struct {
	// MetricsAddr is AKF_METRICS_ADDR, the optional scrape listener of
	// factoryd and the worker. Empty is off. An address that is not loopback
	// needs MetricsToken.
	MetricsAddr string
	// MetricsToken is AKF_METRICS_TOKEN, the bearer token the scrape endpoint
	// requires. It redacts itself in every printing path.
	MetricsToken secretref.Secret
	// HealthAddr is AKF_HEALTH_ADDR, the worker's /healthz and /readyz
	// listener. Empty is off.
	HealthAddr string
	// StartupRetryTimeout is AKF_STARTUP_RETRY_TIMEOUT, the total time the
	// worker retries an unreachable dependency at start. Zero, the default,
	// retries until the process is stopped.
	StartupRetryTimeout time.Duration
	// WorkerStopTimeout is AKF_WORKER_STOP_TIMEOUT, how long a stopping
	// worker lets in-flight activities finish. Default
	// DefaultWorkerStopTimeout.
	WorkerStopTimeout time.Duration
	// RetentionBatch is AKF_RETENTION_BATCH, the rows one retention statement
	// deletes. Zero is the workflow default.
	RetentionBatch int
	// SkipBranchRuleset is AKF_REQUIRE_BRANCH_RULESET=0, which turns the
	// worker's default-branch ruleset check off. Only the value 0 does, and
	// only with AKF_DEV; unset or any other value keeps the check on.
	SkipBranchRuleset bool
	// WebhookSecret is GITHUB_WEBHOOK_SECRET, the HMAC key of GitHub
	// webhooks. Unset rejects every webhook.
	WebhookSecret secretref.Secret
}

// Temporal is how a process reaches Temporal: the TEMPORAL_* variables.
// APIKey and the TLS files are optional; an API key turns on TLS, and a
// client certificate and key are set together. TaskQueue is the raw
// TEMPORAL_TASK_QUEUE prefix; empty is the workflow default.
type Temporal struct {
	Address    string
	Namespace  string
	APIKey     secretref.Secret
	TLSCert    string
	TLSKey     string
	TLSCA      string
	ServerName string
	TaskQueue  string
}

// DefaultWorkerStopTimeout is how long a stopping worker lets in-flight
// activities finish when AKF_WORKER_STOP_TIMEOUT is unset. With the worker's
// loop and telemetry bounds it stays below the Helm chart's 150s termination
// grace period, so SIGTERM drains activities instead of abandoning them to a
// timeout. Platforms with a shorter grace period set AKF_WORKER_STOP_TIMEOUT.
const DefaultWorkerStopTimeout = 100 * time.Second

// ErrMetricsExposed is returned for a scrape address that would publish
// process counters to the network without a bearer token.
var ErrMetricsExposed = errors.New("telemetry: a scrape address that is not loopback needs AKF_METRICS_TOKEN")

// CheckMetricsAddress refuses an address that is reachable beyond this host
// unless a bearer token is set. The counters are low-cardinality and carry no
// identifier, but they are still operational detail, so the endpoint is off
// unless an address is given and is authenticated or loopback only.
func CheckMetricsAddress(addr string, token bool) error {
	if addr == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("AKF_METRICS_ADDR: %w", err)
	}
	if token || host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return ErrMetricsExposed
}

func resolveProcess(lookup Lookup, dev bool) (Process, error) {
	p := Process{
		MetricsAddr:   lookup("AKF_METRICS_ADDR"),
		MetricsToken:  envSecret(lookup, "AKF_METRICS_TOKEN"),
		HealthAddr:    lookup("AKF_HEALTH_ADDR"),
		WebhookSecret: envSecret(lookup, "GITHUB_WEBHOOK_SECRET"),
	}
	if err := CheckMetricsAddress(p.MetricsAddr, !p.MetricsToken.IsZero()); err != nil {
		return Process{}, err
	}
	if p.HealthAddr != "" {
		if _, _, err := net.SplitHostPort(p.HealthAddr); err != nil {
			return Process{}, fmt.Errorf("AKF_HEALTH_ADDR: %w", err)
		}
	}
	if raw := lookup("AKF_STARTUP_RETRY_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Process{}, errors.New("AKF_STARTUP_RETRY_TIMEOUT must be a duration of 0 or more")
		}
		p.StartupRetryTimeout = d
	}
	p.WorkerStopTimeout = DefaultWorkerStopTimeout
	if raw := lookup("AKF_WORKER_STOP_TIMEOUT"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > time.Hour {
			return Process{}, fmt.Errorf("AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h, got %q", raw)
		}
		p.WorkerStopTimeout = d
	}
	if raw := lookup("AKF_RETENTION_BATCH"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return Process{}, errors.New("AKF_RETENTION_BATCH must be a positive integer")
		}
		p.RetentionBatch = n
	}
	p.SkipBranchRuleset = lookup("AKF_REQUIRE_BRANCH_RULESET") == "0"
	if p.SkipBranchRuleset && !dev {
		return Process{}, errors.New("AKF_REQUIRE_BRANCH_RULESET=0 is allowed only when AKF_DEV is on")
	}
	return p, nil
}

func resolveTemporal(lookup Lookup) (Temporal, error) {
	t := Temporal{
		Address:    lookup("TEMPORAL_ADDRESS"),
		Namespace:  lookup("TEMPORAL_NAMESPACE"),
		APIKey:     envSecret(lookup, "TEMPORAL_API_KEY"),
		TLSCert:    lookup("TEMPORAL_TLS_CERT"),
		TLSKey:     lookup("TEMPORAL_TLS_KEY"),
		TLSCA:      lookup("TEMPORAL_TLS_CA"),
		ServerName: lookup("TEMPORAL_TLS_SERVER_NAME"),
		TaskQueue:  lookup("TEMPORAL_TASK_QUEUE"),
	}
	if (t.TLSCert == "") != (t.TLSKey == "") {
		return Temporal{}, errors.New("TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together")
	}
	return t, nil
}

// envSecret reads the secret in the environment variable name through
// internal/secretref, as an env:name reference, so it redacts itself and its
// surrounding whitespace is trimmed like every other secret. Unset or empty is
// the zero Secret.
func envSecret(lookup Lookup, name string) secretref.Secret {
	secret, err := secretref.Ref{Scheme: secretref.SchemeEnv, Name: name}.Resolve(lookup)
	if err != nil {
		return secretref.Secret{}
	}
	return secret
}
