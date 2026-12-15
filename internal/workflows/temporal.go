package workflows

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"go.opentelemetry.io/otel/propagation"
	"go.temporal.io/sdk/client"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
	tlog "go.temporal.io/sdk/log"
)

// TemporalConfig is how a process reaches Temporal.
// APIKey and the TLS files are optional. An API key turns on TLS.
// Cert and key together are the client certificate for Temporal Cloud mTLS.
type TemporalConfig struct {
	Address    string
	Namespace  string
	APIKey     string
	TLSCert    string
	TLSKey     string
	TLSCA      string
	ServerName string
}

// TemporalFromConfig is the connection config.Load read from the TEMPORAL_*
// variables.
func TemporalFromConfig(t config.Temporal) TemporalConfig {
	return TemporalConfig{
		Address:    t.Address,
		Namespace:  t.Namespace,
		APIKey:     t.APIKey.Reveal(),
		TLSCert:    t.TLSCert,
		TLSKey:     t.TLSKey,
		TLSCA:      t.TLSCA,
		ServerName: t.ServerName,
	}
}

// Options builds a client configuration. It does not dial.
func (c TemporalConfig) Options() (client.Options, error) {
	if c.Address == "" {
		return client.Options{}, errors.New("TEMPORAL_ADDRESS is unset")
	}
	namespace := c.Namespace
	if namespace == "" {
		namespace = "default"
	}
	// The SDK logs through the process's slog default, so its lines follow
	// AKF_LOG_FORMAT and AKF_LOG_LEVEL instead of the SDK's own text logger.
	opts := client.Options{HostPort: c.Address, Namespace: namespace, Logger: tlog.NewStructuredLogger(slog.Default())}
	tracing, err := temporalotel.NewTracingInterceptor(temporalTracerOptions())
	if err != nil {
		return client.Options{}, fmt.Errorf("temporal tracing: %w", err)
	}
	// SDK metrics (task-queue latency, workflow task failures, activity
	// outcomes) and spans go to the process's OpenTelemetry providers, which
	// otelx.Start installs when an OTLP endpoint is configured; otherwise the
	// global providers are no-ops and nothing is exported. A worker built
	// from this client inherits both.
	opts.MetricsHandler = temporalotel.NewMetricsHandler(temporalotel.MetricsHandlerOptions{
		UseMonotonicCounters: true,
		OnError: func(err error) {
			slog.Warn("temporal metric not recorded", "error", err)
		},
	})
	opts.Interceptors = []interceptor.ClientInterceptor{tracing}
	if c.APIKey != "" {
		opts.Credentials = client.NewAPIKeyStaticCredentials(c.APIKey)
	}
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return client.Options{}, err
	}
	if tlsConfig != nil {
		opts.ConnectionOptions.TLS = tlsConfig
	}
	return opts, nil
}

// temporalTracerOptions propagate only the W3C trace context, as otelx
// does for HTTP: no baggage crosses into workflow or activity headers.
func temporalTracerOptions() temporalotel.TracerOptions {
	return temporalotel.TracerOptions{DisableBaggage: true, TextMapPropagator: propagation.TraceContext{}}
}

// Dial connects to the Temporal frontend. The caller closes the client.
func Dial(cfg TemporalConfig) (client.Client, error) {
	opts, err := cfg.Options()
	if err != nil {
		return nil, err
	}
	return client.Dial(opts)
}

func (c TemporalConfig) tlsConfig() (*tls.Config, error) {
	if (c.TLSCert == "") != (c.TLSKey == "") {
		return nil, errors.New("TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together")
	}
	if c.TLSCert == "" && c.TLSCA == "" && c.ServerName == "" {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.ServerName}
	if c.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(c.TLSCert, c.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("temporal client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if c.TLSCA != "" {
		pem, err := os.ReadFile(c.TLSCA) // #nosec G304 -- path is the operator TEMPORAL_TLS_CA file, not request input
		if err != nil {
			return nil, fmt.Errorf("temporal CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("temporal CA contains no certificates")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}
