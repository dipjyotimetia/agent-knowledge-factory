package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
)

func TestVersionCommandPrintsTheStamp(t *testing.T) {
	if buildinfo.Version != "dev" {
		t.Fatalf("unstamped version = %s", buildinfo.Version)
	}
	cmd := newRoot()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "kfactory dev\n" {
		t.Fatalf("version command = %q", buf.String())
	}
	bin := filepath.Join(t.TempDir(), "kfactory")
	build := exec.Command("go", "build", "-o", bin, "-ldflags", "-X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=vtest", ".")
	build.Env = os.Environ()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if string(out) != "kfactory vtest\n" {
		t.Fatalf("stamped version = %q", out)
	}
}
