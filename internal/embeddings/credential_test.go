package embeddings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The provider key is read through internal/secretref: env: or file:, never
// oauth: or a literal, and an unset key names the reference, not a value.
func TestCredentialResolvesThroughSecretRef(t *testing.T) {
	lookup := func(k string) string {
		if k == "EMB_KEY" {
			return "env-key"
		}
		return ""
	}
	if got, err := credential("env:EMB_KEY", lookup); err != nil || got != "env-key" {
		t.Fatalf("env: %q %v", got, err)
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := credential("file:"+path, lookup); err != nil || got != "file-key" {
		t.Fatalf("file: %q %v", got, err)
	}
	for _, ref := range []string{"env:MISSING", "oauth:EMB_KEY", "sk-literal-key", ""} {
		_, err := credential(ref, lookup)
		if err == nil {
			t.Fatalf("%q resolved", ref)
		}
		if strings.Contains(err.Error(), "sk-literal-key") {
			t.Fatalf("error repeats the rejected value: %v", err)
		}
	}
}
