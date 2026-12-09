// Package secretref is the one resolver for outbound and shared secret
// references. A reference names where a secret lives, never the secret:
//
//	env:NAME     the process environment variable NAME
//	oauth:NAME   the process environment variable AKF_OAUTH_NAME
//	file:/path   the contents of an absolute file path (a mounted secret)
//
// env: and oauth: use the connector SDK grammar (akfsource.ParseSecretRef).
// Anything else, including a literal secret, is refused. A resolved value is a
// Secret, which redacts itself in every printing, logging and encoding path.
package secretref

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Reference schemes.
const (
	SchemeEnv   = akfsource.SecretEnv
	SchemeOAuth = akfsource.SecretOAuth
	SchemeFile  = "file"
)

// MaxFileBytes caps a file: secret. A larger file is refused, not truncated.
const MaxFileBytes = 64 << 10

const maxPathBytes = 4096

// Ref is a parsed reference. Name is the variable name for env: and oauth:,
// and the absolute path for file:.
type Ref struct {
	Scheme string
	Name   string
}

// String is the canonical reference text. It never holds a secret value.
func (r Ref) String() string { return r.Scheme + ":" + r.Name }

// Parse checks ref against the grammar. With allowed schemes, a reference
// of any other scheme is refused. The error never repeats ref, because a
// malformed reference may be a pasted secret.
func Parse(ref string, allowed ...string) (Ref, error) {
	var out Ref
	scheme, rest, _ := strings.Cut(ref, ":")
	if scheme == SchemeFile {
		if rest == "" || strings.ContainsRune(rest, 0) || len(rest) > maxPathBytes ||
			!filepath.IsAbs(rest) || filepath.Clean(rest) != rest {
			return Ref{}, errors.New("secret reference file: needs a clean absolute path")
		}
		out = Ref{Scheme: SchemeFile, Name: rest}
	} else {
		parsed, err := akfsource.ParseSecretRef(ref)
		if err != nil {
			return Ref{}, errors.New("secret reference must be env:NAME, oauth:NAME or file:/absolute/path")
		}
		out = Ref{Scheme: parsed.Kind, Name: parsed.Name}
	}
	if len(allowed) > 0 && !slices.Contains(allowed, out.Scheme) {
		return Ref{}, fmt.Errorf("secret reference must use %s", schemeList(allowed))
	}
	return out, nil
}

// Validate reports whether ref is a well-formed reference of an allowed
// scheme. It does not read the secret.
func Validate(ref string, allowed ...string) error {
	_, err := Parse(ref, allowed...)
	return err
}

// Resolve parses ref and reads the secret it names. lookup reads the process
// environment for env: and oauth:. Surrounding whitespace is trimmed, so a
// mounted file may end in a newline. An unset, empty or unreadable secret is
// an error that names the reference and never the value.
func Resolve(ref string, lookup func(string) string, allowed ...string) (Secret, error) {
	parsed, err := Parse(ref, allowed...)
	if err != nil {
		return Secret{}, err
	}
	return parsed.Resolve(lookup)
}

// Resolve reads the secret r names. See the package function Resolve.
func (r Ref) Resolve(lookup func(string) string) (Secret, error) {
	var raw string
	switch r.Scheme {
	case SchemeEnv, SchemeOAuth:
		if lookup == nil {
			return Secret{}, fmt.Errorf("secret %s is unset", r)
		}
		raw = lookup(akfsource.EnvKey(akfsource.SecretRef{Kind: r.Scheme, Name: r.Name}))
	case SchemeFile:
		value, err := readFile(r.Name)
		if err != nil {
			return Secret{}, fmt.Errorf("secret %s: %w", r, err)
		}
		raw = value
	default:
		return Secret{}, errors.New("secret reference has an unknown scheme")
	}
	value := strings.TrimSpace(raw)
	if value == "" {
		return Secret{}, fmt.Errorf("secret %s is unset", r)
	}
	return Secret{value: &value}, nil
}

func readFile(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- the path is an operator-configured file: reference, not request input
	if err != nil {
		return "", errors.New("cannot be read")
	}
	defer func() { _ = f.Close() }() // read-only file: a close error loses nothing
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("is not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return "", errors.New("cannot be read")
	}
	if len(raw) > MaxFileBytes {
		return "", fmt.Errorf("is larger than %d bytes", MaxFileBytes)
	}
	return string(raw), nil
}

func schemeList(allowed []string) string {
	parts := make([]string, len(allowed))
	for i, s := range allowed {
		switch s {
		case SchemeFile:
			parts[i] = "file:/absolute/path"
		default:
			parts[i] = s + ":NAME"
		}
	}
	return strings.Join(parts, " or ")
}

const redacted = "[REDACTED]"

// Secret is a resolved secret value. Every formatting, logging and encoding
// path yields [REDACTED]. Reveal returns the value for the one place that
// sends it.
//
// The value sits behind a pointer so that paths which bypass every method,
// such as fmt's %p on a non-pointer, print an address and never the bytes.
type Secret struct {
	value *string
}

// Reveal returns the secret value. Call it only where the value is used.
func (s Secret) Reveal() string {
	if s.value == nil {
		return ""
	}
	return *s.value
}

// IsZero reports whether no value was resolved.
func (s Secret) IsZero() bool { return s.Reveal() == "" }

// String implements fmt.Stringer.
func (Secret) String() string { return redacted }

// GoString implements fmt.GoStringer, so %#v is redacted too.
func (Secret) GoString() string { return redacted }

// Format implements fmt.Formatter, so every verb and flag (%d, %c, %08x,
// %U and the rest) writes [REDACTED] instead of the struct's fields.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON implements json.Marshaler.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText implements encoding.TextMarshaler.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
