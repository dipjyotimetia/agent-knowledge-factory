package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
)

func writeRun(t *testing.T, report showcase.Report, events ...string) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"demo-report.json": string(raw), "demo-report.md": "# summary\n", "go-test.json": strings.Join(events, "\n") + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func cleanReport() showcase.Report {
	r := showcase.Report{SchemaVersion: 1, Label: showcase.Label, Synthetic: true}
	for _, id := range showcase.ScenarioIDs {
		r.Scenarios = append(r.Scenarios, showcase.ScenarioResult{ID: id, Name: id, Status: showcase.StatusPassed})
	}
	return r
}

const (
	passRequired = `{"Action":"pass","Package":"p","Test":"Test38ADemoV2SixScenarios"}`
	skipped      = `{"Action":"skip","Package":"p","Test":"Test38GLiveTemporalScenarios"}`
)

// 38-A and 38-H: the check passes a clean run and fails on a skipped test, a
// failed test, a missing required test, a failed scenario and a missing live
// run. A skip is never a pass.
func Test38AReleaseCheckFailsOnSkipsFailuresAndMissingProof(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"-dir", writeRun(t, cleanReport(), passRequired)}, &out, &errOut); code != 0 {
		t.Fatalf("a clean run failed: %s", errOut.String())
	}
	bad := cleanReport()
	bad.Scenarios[2].Status = showcase.StatusFailed
	cases := map[string]struct {
		dir  string
		args []string
	}{
		"skipped test":         {writeRun(t, cleanReport(), passRequired, skipped), nil},
		"failed test":          {writeRun(t, cleanReport(), passRequired, `{"Action":"fail","Package":"p","Test":"Test38ELater"}`), nil},
		"required not run":     {writeRun(t, cleanReport()), nil},
		"failed scenario":      {writeRun(t, bad, passRequired), nil},
		"live run required":    {writeRun(t, cleanReport(), passRequired), []string{"-require-live"}},
		"go test exit nonzero": {writeRun(t, cleanReport(), passRequired), []string{"-test-exit", "1"}},
		"missing directory":    {filepath.Join(t.TempDir(), "absent"), nil},
	}
	for name, c := range cases {
		out.Reset()
		errOut.Reset()
		if code := run(append([]string{"-dir", c.dir}, c.args...), &out, &errOut); code == 0 {
			t.Errorf("%s: the check passed", name)
		}
	}
}
