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

// kfactory eval harvest needs an output file and a database; it is listed
// under eval.
func TestEvalHarvestCommand(t *testing.T) {
	root := newRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"eval", "harvest"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("harvest without --out: %v", err)
	}
	root = newRoot()
	out.Reset()
	root.SetOut(&out)
	root.SetArgs([]string{"eval", "--help"})
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "harvest") {
		t.Fatalf("eval help: %s %v", out.String(), err)
	}
}
