package api

import (
	"os/exec"
	"strings"
	"testing"
)

func TestAPIDoesNotImportWorkflows(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{join .Deps \"\\n\"}}", ".").CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasSuffix(line, "/internal/workflows") {
			t.Fatalf("api imports workflows: %s", line)
		}
	}
}
