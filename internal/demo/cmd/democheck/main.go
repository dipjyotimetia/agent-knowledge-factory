// Command democheck is the release check of the V2 banking showcase (KF-38). It
// reads what `make demo-v2` produced, prints the Markdown summary and exits
// nonzero when the run is not a clean pass: a failed scenario, a missing or
// unverifiable report, a skipped test, a failed test or a required live run that
// did not happen.
//
// It reads files only. It starts nothing, merges nothing and holds no credential.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// testEvent is one line of `go test -json`.
type testEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("democheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "demo-out", "directory holding demo-report.json, demo-report.md and go-test.json")
	testExit := fs.Int("test-exit", 0, "exit status of the go test run")
	requireLive := fs.Bool("require-live", false, "fail unless the report holds a passed live Temporal re-run")
	required := fs.String("require", "Test38ADemoV2SixScenarios", "comma separated tests that must have run and passed")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var problems []string
	if *testExit != 0 {
		problems = append(problems, fmt.Sprintf("go test exited %d", *testExit))
	}
	raw, err := os.ReadFile(filepath.Join(*dir, "demo-report.json")) // #nosec G304 -- operator-chosen output directory
	var report showcase.Report
	switch {
	case err != nil:
		problems = append(problems, "demo-report.json is missing: "+err.Error())
	case json.Unmarshal(raw, &report) != nil:
		problems = append(problems, "demo-report.json is not valid JSON")
	default:
		if err := report.Verify(); err != nil {
			problems = append(problems, "the report does not verify: "+err.Error())
		}
		if *requireLive && len(report.Live) == 0 {
			problems = append(problems, "a live Temporal run was required and the report holds none")
		}
	}
	if md, err := os.ReadFile(filepath.Join(*dir, "demo-report.md")); err == nil { // #nosec G304 -- operator-chosen output directory
		if _, err := stdout.Write(md); err != nil {
			problems = append(problems, "the markdown report could not be written: "+err.Error())
		}
	}
	problems = append(problems, checkTests(filepath.Join(*dir, "go-test.json"), strings.Split(*required, ","))...)
	if len(problems) > 0 {
		fmt.Fprintln(stderr, "\nshowcase check failed:")
		for _, p := range problems {
			fmt.Fprintln(stderr, " -", p)
		}
		return 1
	}
	fmt.Fprintf(stdout, "\nshowcase check passed: %d scenarios, %d skipped tests, report %s\n", len(report.Scenarios), 0, filepath.Join(*dir, "demo-report.json"))
	return 0
}

// checkTests reads a `go test -json` stream. A skipped or failed test, or a
// required test that did not pass, is a problem: a skip is never a pass.
func checkTests(path string, required []string) []string {
	f, err := os.Open(path) // #nosec G304 -- operator-chosen output directory
	if err != nil {
		return []string{"go-test.json is missing: " + err.Error()}
	}
	defer func() { _ = f.Close() }() // read-only: a close error loses nothing
	passed := map[string]bool{}
	var problems []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var ev testEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Test == "" {
			continue
		}
		switch ev.Action {
		case "pass":
			passed[ev.Test] = true
		case "skip":
			problems = append(problems, "test skipped: "+ev.Test)
		case "fail":
			problems = append(problems, "test failed: "+ev.Test)
		}
	}
	if err := sc.Err(); err != nil {
		// A truncated read could hide a failed or skipped test.
		problems = append(problems, "go-test.json could not be read: "+err.Error())
	}
	for _, name := range required {
		if name = strings.TrimSpace(name); name != "" && !passed[name] {
			problems = append(problems, "required test did not pass: "+name)
		}
	}
	return problems
}
