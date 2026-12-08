package embeddings

import (
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
)

// Build returns the engine the process serves with. An empty provider leaves
// the embedder unset, which is the default: lexical search does not call one.
// A configured provider is attached and the data policy is copied onto the
// ranking so a query is not sent until the operator has named the policy.
func Build(cfg config.Embeddings, ranking retrieval.Config, lookup func(string) string) (retrieval.Engine, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	ranking.VectorDataPolicy = cfg.DataPolicy
	if cfg.Provider == "" {
		return retrieval.Engine{Config: ranking}, nil
	}
	provider, err := newProvider(cfg, lookup)
	if err != nil {
		return retrieval.Engine{}, err
	}
	return retrieval.Engine{Config: ranking, Embedder: instrument(provider, cfg.Provider)}, nil
}

func newProvider(cfg config.Embeddings, lookup func(string) string) (retrieval.Embedder, error) {
	switch cfg.Provider {
	case "hash":
		return Hashing{Dim: cfg.Dimensions, Version: cfg.ModelVersion}, nil
	case "openai":
		key, err := credential(cfg.CredentialRef, lookup)
		if err != nil {
			return nil, err
		}
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		return OpenAICompatible{
			BaseURL: cfg.BaseURL, Model: cfg.Model, Dimensions: cfg.Dimensions, Version: cfg.ModelVersion,
			APIKey: key, AuthHeader: cfg.AuthHeader, APIVersion: cfg.APIVersion, Batch: cfg.BatchSize,
			HTTP: &http.Client{Timeout: timeout}, AllowPersonalData: cfg.AllowPersonalData, AllowedHosts: cfg.AllowedHosts,
		}, nil
	default:
		return nil, fmt.Errorf("unknown embedding provider %q", cfg.Provider)
	}
}

// credential resolves embeddings.credential_ref (env:NAME or
// file:/absolute/path) through internal/secretref.
func credential(ref string, lookup func(string) string) (string, error) {
	secret, err := secretref.Resolve(ref, lookup, secretref.SchemeEnv, secretref.SchemeFile)
	if err != nil {
		return "", fmt.Errorf("embedding credential_ref: %w", err)
	}
	return secret.Reveal(), nil
}
