package akfsource

import (
	"errors"
	"regexp"
	"strings"
)

// Secret reference kinds. The value after the colon is a name, never the
// secret itself.
const (
	SecretEnv   = "env"
	SecretOAuth = "oauth"
)

var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// SecretRef is a credential reference. Name is a lookup key.
type SecretRef struct {
	Kind string
	Name string
}

// ParseSecretRef accepts env:NAME and oauth:NAME. env:NAME is read from the
// process environment under NAME. oauth:NAME is read under AKF_OAUTH_NAME,
// which a process may fill from a local secret store at start. Anything else,
// including a literal token, is refused.
func ParseSecretRef(ref string) (SecretRef, error) {
	kind, name, ok := strings.Cut(ref, ":")
	if !ok || (kind != SecretEnv && kind != SecretOAuth) || !secretName.MatchString(name) {
		return SecretRef{}, errors.New("credential reference must be env:NAME or oauth:NAME")
	}
	return SecretRef{Kind: kind, Name: name}, nil
}

// EnvKey is the environment variable a resolver reads for ref. oauth:NAME
// maps to AKF_OAUTH_NAME so the two forms cannot collide.
func EnvKey(ref SecretRef) string {
	if ref.Kind == SecretOAuth {
		return "AKF_OAUTH_" + ref.Name
	}
	return ref.Name
}
