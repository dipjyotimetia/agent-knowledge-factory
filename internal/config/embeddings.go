package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
)

// Embeddings is the optional embedding provider. Provider is empty (off),
// "hash" (local, for tests and air-gapped comparisons) or "openai" (any
// OpenAI-compatible HTTP endpoint: OpenAI, Azure OpenAI, Ollama, vLLM).
// CredentialRef is env:NAME or file:/absolute/path. The secret is not a field of this struct.
// DataPolicy is an operator label for the provider's data terms: it is
// required, stored with every vector row and copied onto the ranking, and no
// vector query is sent while it is empty. It does not change what is sent;
// AllowPersonalData and AllowedHosts do.
type Embeddings struct {
	Provider      string        `yaml:"provider"`
	BaseURL       string        `yaml:"base_url"`
	Model         string        `yaml:"model"`
	Dimensions    int           `yaml:"dimensions"`
	ModelVersion  string        `yaml:"model_version"`
	CredentialRef string        `yaml:"credential_ref"`
	AuthHeader    string        `yaml:"auth_header"`
	APIVersion    string        `yaml:"api_version"`
	DataPolicy    string        `yaml:"data_policy"`
	BatchSize     int           `yaml:"batch_size"`
	Timeout       time.Duration `yaml:"-"`
	TimeoutRaw    string        `yaml:"timeout"`
	// Interval is how often the re-embed workflow runs. Zero means one hour.
	Interval    time.Duration `yaml:"-"`
	IntervalRaw string        `yaml:"interval"`

	// AllowPersonalData sends text that policy.FindPII matches unredacted.
	// Off by default: such text is embedded as its redacted view.
	AllowPersonalData bool `yaml:"allow_personal_data"`
	// AllowedHosts pins the provider host (see internal/config/privacy.go).
	AllowedHosts []string `yaml:"allowed_hosts"`
}

// Resolve applies environment overrides and checks the provider.
func (e Embeddings) Resolve(lookup Lookup) (Embeddings, error) {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	if v := strings.TrimSpace(lookup("AKF_EMBEDDINGS_PROVIDER")); v != "" {
		e.Provider = v
	}
	e.Provider = strings.ToLower(strings.TrimSpace(e.Provider))
	e.BaseURL = firstNonEmpty(lookup("AKF_EMBEDDINGS_BASE_URL"), e.BaseURL)
	e.Model = firstNonEmpty(lookup("AKF_EMBEDDINGS_MODEL"), e.Model)
	e.ModelVersion = firstNonEmpty(lookup("AKF_EMBEDDINGS_MODEL_VERSION"), e.ModelVersion, "v1")
	e.CredentialRef = firstNonEmpty(lookup("AKF_EMBEDDINGS_CREDENTIAL_REF"), e.CredentialRef)
	e.AuthHeader = strings.ToLower(firstNonEmpty(lookup("AKF_EMBEDDINGS_AUTH_HEADER"), e.AuthHeader, "authorization"))
	e.APIVersion = firstNonEmpty(lookup("AKF_EMBEDDINGS_API_VERSION"), e.APIVersion)
	e.DataPolicy = firstNonEmpty(lookup("AKF_EMBEDDINGS_DATA_POLICY"), e.DataPolicy)
	if raw := firstNonEmpty(lookup("AKF_EMBEDDINGS_DIMENSIONS"), ""); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Embeddings{}, fmt.Errorf("AKF_EMBEDDINGS_DIMENSIONS: %w", err)
		}
		e.Dimensions = n
	}
	if raw := firstNonEmpty(lookup("AKF_EMBEDDINGS_BATCH_SIZE"), ""); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Embeddings{}, fmt.Errorf("AKF_EMBEDDINGS_BATCH_SIZE: %w", err)
		}
		e.BatchSize = n
	}
	timeout := firstNonEmpty(lookup("AKF_EMBEDDINGS_TIMEOUT"), e.TimeoutRaw)
	interval := firstNonEmpty(lookup("AKF_EMBEDDINGS_INTERVAL"), e.IntervalRaw)
	var err error
	if e.Timeout, err = resolveDuration("embeddings.timeout", timeout, 30*time.Second); err != nil {
		return Embeddings{}, err
	}
	if e.Interval, err = resolveDuration("embeddings.interval", interval, time.Hour); err != nil {
		return Embeddings{}, err
	}
	if e.BatchSize == 0 {
		e.BatchSize = 16
	}
	if e.Provider == "hash" && e.Dimensions == 0 {
		e.Dimensions = 64
	}
	if err := e.validate(); err != nil {
		return Embeddings{}, err
	}
	return e, nil
}

func (e Embeddings) validate() error {
	switch e.Provider {
	case "":
		return nil
	case "hash", "openai":
	default:
		return errors.New("embeddings.provider must be hash or openai")
	}
	if e.DataPolicy == "" || len(e.DataPolicy) > 64 {
		return errors.New("embeddings.data_policy is required when a provider is set")
	}
	if e.ModelVersion == "" || len(e.ModelVersion) > 64 {
		return errors.New("embeddings.model_version is invalid")
	}
	if e.BatchSize < 1 || e.BatchSize > 64 {
		return errors.New("embeddings.batch_size must be from 1 to 64")
	}
	if e.Timeout < time.Second || e.Timeout > 2*time.Minute {
		return errors.New("embeddings.timeout must be from 1s to 2m")
	}
	if e.Interval < time.Minute {
		return errors.New("embeddings.interval must be at least 1m")
	}
	switch e.AuthHeader {
	case "authorization", "api-key":
	default:
		return errors.New("embeddings.auth_header must be authorization or api-key")
	}
	if e.Provider == "hash" {
		if e.Dimensions < 1 || e.Dimensions > 4096 {
			return errors.New("embeddings.dimensions must be from 1 to 4096")
		}
		return nil
	}
	if e.BaseURL == "" || e.Model == "" {
		return errors.New("embeddings.base_url and embeddings.model are required")
	}
	if strings.Contains(e.BaseURL, "@") || strings.Contains(strings.ToLower(e.BaseURL), "api_key=") {
		return errors.New("embeddings.base_url must not carry credentials")
	}
	if err := secretref.Validate(e.CredentialRef, secretref.SchemeEnv, secretref.SchemeFile); err != nil {
		return errors.New("embeddings.credential_ref must be env:NAME or file:/absolute/path")
	}
	if e.Dimensions < 1 || e.Dimensions > 4096 {
		return errors.New("embeddings.dimensions must be from 1 to 4096")
	}
	return nil
}
