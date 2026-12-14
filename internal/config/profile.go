package config

import (
	"errors"
	"fmt"
	"strings"
)

// Deployment profiles (AKF_PROFILE, file: profile). The empty profile is the
// historical behavior and changes nothing. A hosted deployment names one.
const (
	// ProfileRetrieval serves approved releases only: search, context, get
	// and reads. It runs no worker, holds no Temporal address and no GitHub
	// credential, and refuses every write that only a worker would drain
	// (gap intake, feedback, experience events, reviewer actions and both
	// webhooks) instead of accepting work that never completes.
	ProfileRetrieval = "retrieval"
	// ProfileFactory is the full factory: the API with intake and review plus
	// one live worker. Intake persists in PostgreSQL while Temporal is
	// unavailable; /readyz reports the queued backlog separately.
	ProfileFactory = "factory"
)

// RetrievalOnly reports the retrieval-only profile.
func (c Config) RetrievalOnly() bool { return c.Profile == ProfileRetrieval }

func resolveProfile(file string, lookup Lookup) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(firstNonEmpty(lookup("AKF_PROFILE"), file)))
	switch raw {
	case "", ProfileRetrieval, ProfileFactory:
		return raw, nil
	default:
		return "", fmt.Errorf("AKF_PROFILE must be %s or %s", ProfileRetrieval, ProfileFactory)
	}
}

// retrievalOnlyRefused are the settings a retrieval-only process must not
// hold: a GitHub write credential or a Temporal address. Holding one would
// mean the deployment is not what it says, so the process refuses to start.
var retrievalOnlyRefused = []string{"GITHUB_APP_ID", "GITHUB_APP_TOKEN", "GITHUB_APP_INSTALLATION_ID", "GITHUB_APP_PRIVATE_KEY"}

// ValidateProfile checks the settings the profile requires or forbids of a
// serving process (factoryd, factory-worker). kfactory does not call it: a
// one-off job may share the environment without being the deployment.
func (c Config) ValidateProfile(lookup Lookup) error {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	restoring, err := ParseSwitch("AKF_RESTORE_MODE", lookup("AKF_RESTORE_MODE"), false)
	if err != nil {
		return err
	}
	if restoring {
		return errors.New("AKF_RESTORE_MODE: API and worker must stay offline until the restored workspace is verified; use kfactory for operator actions")
	}
	switch c.Profile {
	case ProfileRetrieval:
		var problems []string
		for _, name := range retrievalOnlyRefused {
			if strings.TrimSpace(lookup(name)) != "" {
				problems = append(problems, name+" is set")
			}
		}
		if ref := c.Publication.GitHub.PrivateKeyRef; strings.HasPrefix(ref, "env:") && strings.TrimSpace(lookup(strings.TrimPrefix(ref, "env:"))) != "" {
			problems = append(problems, "the GitHub App private key ("+ref+") is set")
		}
		if c.Temporal.Address != "" {
			problems = append(problems, "TEMPORAL_ADDRESS is set")
		}
		if len(problems) > 0 {
			return errors.New("the retrieval profile (AKF_PROFILE=retrieval) holds no GitHub credential and no Temporal address: " + strings.Join(problems, "; "))
		}
	case ProfileFactory:
		if c.Temporal.Address == "" {
			return errors.New("the factory profile (AKF_PROFILE=factory) needs TEMPORAL_ADDRESS: reviewer actions and the worker run on Temporal")
		}
	}
	return nil
}
