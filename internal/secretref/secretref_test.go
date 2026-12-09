package secretref

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sentinel = "s3cr3t-sentinel-value"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestParseGrammar(t *testing.T) {
	good := map[string]Ref{
		"env:AKF_TOKEN":       {SchemeEnv, "AKF_TOKEN"},
		"oauth:NOTION":        {SchemeOAuth, "NOTION"},
		"file:/run/secrets/k": {SchemeFile, "/run/secrets/k"},
	}
	for in, want := range good {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Fatalf("Parse(%q) = %+v, %v", in, got, err)
		}
		if got.String() != in {
			t.Fatalf("String() = %q, want %q", got.String(), in)
		}
		if err := Validate(in); err != nil {
			t.Fatalf("Validate(%q): %v", in, err)
		}
	}
	bad := []string{
		"", "env:", "env:1BAD", "env:has-dash", "env:" + strings.Repeat("A", 65),
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789", sentinel, "literal:" + sentinel,
		"file:", "file:relative/path", "file:./x", "file:/a/../b", "file:/a/", "file://a",
		"file:/a\x00b", "file:/" + strings.Repeat("a", 5000), "ENV:NAME", " env:NAME",
	}
	for _, in := range bad {
		if _, err := Parse(in); err == nil {
			t.Fatalf("Parse(%q) accepted", in)
		} else if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("Parse error repeats the input: %v", err)
		}
	}
}

func TestParseAllowedSchemes(t *testing.T) {
	if _, err := Parse("oauth:X", SchemeEnv, SchemeFile); err == nil || !strings.Contains(err.Error(), "env:NAME or file:/absolute/path") {
		t.Fatalf("oauth accepted where only env and file are allowed: %v", err)
	}
	if _, err := Parse("file:/x", SchemeEnv, SchemeOAuth); err == nil {
		t.Fatal("file accepted where only env and oauth are allowed")
	}
	if err := Validate("env:X", SchemeEnv); err != nil {
		t.Fatal(err)
	}
}

func TestResolveEnvAndOAuth(t *testing.T) {
	lookup := env(map[string]string{"TOKEN": "  " + sentinel + "\n", "AKF_OAUTH_NOTION": "oauth-value", "BLANK": " \t\n"})
	s, err := Resolve("env:TOKEN", lookup)
	if err != nil || s.Reveal() != sentinel || s.IsZero() {
		t.Fatalf("env = %q, %v", s.Reveal(), err)
	}
	s, err = Resolve("oauth:NOTION", lookup)
	if err != nil || s.Reveal() != "oauth-value" {
		t.Fatalf("oauth = %q, %v", s.Reveal(), err)
	}
	for _, ref := range []string{"env:MISSING", "env:BLANK", "oauth:TOKEN"} {
		_, err := Resolve(ref, lookup)
		if err == nil || !strings.Contains(err.Error(), ref) {
			t.Fatalf("Resolve(%q) error = %v, want one naming the reference", ref, err)
		}
	}
	if _, err := Resolve("env:TOKEN", nil); err == nil {
		t.Fatal("a nil lookup resolved")
	}
	if _, err := Resolve("env:TOKEN", lookup, SchemeFile); err == nil {
		t.Fatal("a disallowed scheme resolved")
	}
}

func TestResolveFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	if err := os.WriteFile(path, []byte(sentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Resolve("file:"+path, nil)
	if err != nil || s.Reveal() != sentinel {
		t.Fatalf("file = %q, %v", s.Reveal(), err)
	}
	empty := filepath.Join(dir, "empty")
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, bytes.Repeat([]byte("k"), MaxFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "max"), bytes.Repeat([]byte("k"), MaxFileBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve("file:"+filepath.Join(dir, "max"), nil); err != nil {
		t.Fatalf("a file at the cap was refused: %v", err)
	}
	for _, p := range []string{empty, big, dir, filepath.Join(dir, "missing")} {
		_, err := Resolve("file:"+p, nil)
		if err == nil || !strings.Contains(err.Error(), "file:"+p) {
			t.Fatalf("Resolve(file:%s) error = %v", p, err)
		}
	}
}

func TestSecretRedacts(t *testing.T) {
	s, err := Resolve("env:T", env(map[string]string{"T": sentinel}))
	if err != nil {
		t.Fatal(err)
	}
	holder := struct {
		Key Secret
		Ptr *Secret
	}{s, &s}
	outputs := []string{
		s.String(), s.GoString(),
		fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q %x", s, s, s, s, s, s),
		fmt.Sprintf("%v %+v %#v", holder, holder, holder),
	}
	// Verbs a Stringer does not cover print the struct's fields unless
	// Secret implements fmt.Formatter. The verbs are in a slice so vet does
	// not reject the deliberately mismatched arguments.
	verbs := []string{"%d", "%c", "%U", "%o", "%b", "%t", "%e", "%8.3x", "%-10s", "%+d", "%#d", "%p"}
	nested := struct{ Inner struct{ K Secret } }{struct{ K Secret }{s}}
	for _, verb := range verbs {
		for _, v := range []any{s, &s, holder, nested, []Secret{s}, map[string]Secret{"k": s}} {
			outputs = append(outputs, fmt.Sprintf(verb, v))
		}
	}
	if got := fmt.Sprintf("%d", s); got != redacted {
		t.Fatalf("%%d = %q, want %q", got, redacted)
	}
	for _, v := range []any{s, holder} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		outputs = append(outputs, string(raw))
	}
	text, err := s.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	outputs = append(outputs, string(text))
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&buf, nil), slog.NewJSONHandler(&buf, nil)} {
		slog.New(h).Info("x", "secret", s, "holder", holder)
	}
	outputs = append(outputs, buf.String())
	for _, out := range outputs {
		if strings.Contains(out, sentinel) {
			t.Fatalf("secret leaked: %s", out)
		}
	}
	if !strings.Contains(buf.String(), redacted) {
		t.Fatalf("log did not show the redaction marker: %s", buf.String())
	}
	if (Secret{}).IsZero() != true || s.IsZero() {
		t.Fatal("IsZero")
	}
}
