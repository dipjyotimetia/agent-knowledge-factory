package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"
)

// The argument hint names only what the schema declares, never a value or
// an undeclared name the caller sent.
func TestArgumentHint(t *testing.T) {
	schema, ok := parseToolSchema(reportSchema)
	if !ok {
		t.Fatal("unreadable schema")
	}
	const secret = "AKIAABCDEFGHIJKLMNOP"
	for args, want := range map[string]string{
		`{"summary":"s","observed":"o","expected":"e"}`:                                   "field=category reason=required",
		`{"category":"c","summary":["` + secret + `"],"observed":"o","expected":"e"}`:     "field=summary reason=wrong_type want=string",
		`{"category":"c","summary":"s","observed":"o","expected":"e","` + secret + `":1}`: "reason=unknown_argument",
		`[1]`: "reason=not_an_object",
	} {
		got := argumentHint(schema, json.RawMessage(args))
		if !strings.HasPrefix(got, want) || strings.Contains(got, "AKIA") {
			t.Errorf("%s: %q, want %q", args, got, want)
		}
	}
}

// A text cannot close its own untrusted block.
func TestUntrustedBlockTagFollowsText(t *testing.T) {
	a, b := untrustedBlock("x", "one"), untrustedBlock("x", "two")
	if a[:40] == b[:40] || !strings.HasSuffix(a, ">>>\n") {
		t.Fatalf("%q %q", a, b)
	}
}
