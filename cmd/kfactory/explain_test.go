package main

import (
	"bytes"
	"strings"
	"testing"
)

// kfactory explain needs the item it is asked about; it is an operator
// command and its help says what it prints.
func TestExplainCommandNeedsATarget(t *testing.T) {
	root := newRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"explain", "settlement cutoff"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "target") {
		t.Fatalf("explain without --target: %v", err)
	}
	root = newRoot()
	out.Reset()
	root.SetOut(&out)
	root.SetArgs([]string{"explain", "--help"})
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "--target") {
		t.Fatalf("explain help: %s %v", out.String(), err)
	}
}
