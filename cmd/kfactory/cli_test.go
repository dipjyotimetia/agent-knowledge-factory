package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var updateReference = flag.Bool("update", false, "rewrite docs/cli-reference.md")

func walk(cmd *cobra.Command, visit func(*cobra.Command)) {
	visit(cmd)
	for _, child := range cmd.Commands() {
		walk(child, visit)
	}
}

func execute(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	root := newRoot()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	code = run(t.Context(), root, &errOut)
	return code, out.String(), errOut.String()
}

// Every command documents itself the same way and refuses what it does not
// understand.
func TestCommandsFollowTheConventions(t *testing.T) {
	root := newRoot()
	walk(root, func(cmd *cobra.Command) {
		path := cmd.CommandPath()
		if cmd.Short == "" || strings.HasSuffix(cmd.Short, ".") {
			t.Errorf("%s: Short must be set and not end with a period: %q", path, cmd.Short)
		}
		if cmd.Args == nil {
			t.Errorf("%s: declares no argument rule", path)
		}
		if path == "kfactory help" || strings.HasPrefix(path, "kfactory completion") {
			return // written by Cobra
		}
		if !cmd.HasSubCommands() && cmd.Name() != "version" && !strings.Contains(cmd.Example, path) {
			t.Errorf("%s: needs an example that names the command: %q", path, cmd.Example)
		}
		if cmd.Parent() == root && cmd.GroupID == "" && cmd.Name() != "version" {
			t.Errorf("%s: is in no help group", path)
		}
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Usage == "" {
				t.Errorf("%s --%s: no usage", path, f.Name)
			}
			if f.Name == "config" || f.Name == "workspace" {
				t.Errorf("%s: redefines the global flag --%s", path, f.Name)
			}
		})
	})
	if err := root.ValidateArgs(nil); err != nil {
		t.Error(err)
	}
}

// A mistake on the command line exits 2 before any configuration is read, and
// a failure of the command exits 1.
func TestExitCodes(t *testing.T) {
	t.Setenv("AKF_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"help", nil, exitOK, ""},
		{"group help", []string{"gaps"}, exitOK, ""},
		{"unknown command", []string{"serach"}, exitUsage, "did you mean search?"},
		{"unknown subcommand", []string{"gaps", "lst"}, exitUsage, "did you mean list?"},
		{"unknown flag", []string{"gaps", "list", "--nope"}, exitUsage, "kfactory gaps list --help"},
		{"missing argument", []string{"search"}, exitUsage, "accepts 1 arg"},
		{"extra argument", []string{"retain", "now"}, exitUsage, "unknown command"},
		{"missing flag", []string{"publication", "resume", "--reason", "other"}, exitUsage, `"expected-generation" not set`},
		{"bad enum", []string{"gaps", "list", "--format", "yaml"}, exitUsage, "must be one of text, json"},
		{"exclusive flags", []string{"erasure", "erase", "--reason", "takedown", "--term", "a", "--term-stdin"}, exitUsage, "none of the others can be"},
		{"term-stdin without yes", []string{"erasure", "erase", "--reason", "takedown", "--term-stdin"}, exitUsage, "needs --yes"},
		{"live run without --live", []string{"eval", "ablate", "--runner", "model"}, exitUsage, "--live"},
		{"empty baseline", []string{"eval", "replay", "--baseline", "", "--candidate", "x"}, exitUsage, "--empty-baseline"},
		{"empty baseline off", []string{"eval", "replay", "--empty-baseline=false", "--candidate", "x"}, exitUsage, "--baseline is empty"},
		{"bad time", []string{"metrics", "learning", "--from", "junk"}, exitUsage, "RFC 3339"},
		{"bad learning cursor", []string{"learning", "list", "--cursor", "junk"}, exitUsage, "--cursor"},
		{"bad feedback cursor", []string{"feedback", "list", "--cursor", "junk"}, exitUsage, "--cursor"},
		{"help topic", []string{"help", "gaps", "list"}, exitOK, ""},
		{"unknown help topic", []string{"help", "nosuch"}, exitUsage, "unknown command"},
		{"unknown help subtopic", []string{"help", "gaps", "lst"}, exitUsage, "unknown command"},
		{"unknown shell", []string{"completion", "foo"}, exitUsage, "unknown command"},
		{"completion argument", []string{"completion", "bash", "x"}, exitUsage, "unknown command"},
		{"missing config", []string{"gaps", "list"}, exitFailure, "load config"},
	} {
		code, out, errOut := execute(t, tc.args...)
		if code != tc.code || !strings.Contains(errOut, tc.want) {
			t.Errorf("%s: exit %d, want %d; stderr %q", tc.name, code, tc.code, errOut)
		}
		if code != exitOK && out != "" {
			t.Errorf("%s: a failure printed on stdout: %q", tc.name, out)
		}
	}
}

func TestInterruptedCommandExits130(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	root := &cobra.Command{Use: "x", SilenceErrors: true, SilenceUsage: true, RunE: func(cmd *cobra.Command, _ []string) error {
		cancel()
		<-cmd.Context().Done()
		return cmd.Context().Err()
	}}
	root.SetArgs(nil)
	if code := run(ctx, root, &bytes.Buffer{}); code != exitInterrupted {
		t.Fatalf("exit %d", code)
	}
}

// An interrupt at the confirmation prompt ends the command even though the
// read from the terminal cannot be cancelled.
func TestConfirmStopsWhenInterrupted(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	cmd.SetIn(struct{ *readOnly }{&readOnly{r}}) // not an *os.File, so it counts as a terminal
	cmd.SetErr(&bytes.Buffer{})
	if err := confirm(cmd, "ws", "a test", false); err == nil {
		t.Fatal("confirmed without an answer")
	}
}

type readOnly struct{ f *os.File }

func (r *readOnly) Read(p []byte) (int, error) { return r.f.Read(p) }

func TestEnumFlagsComplete(t *testing.T) {
	code, out, _ := execute(t, cobra.ShellCompNoDescRequestCmd, "publication", "hold", "--reason", "")
	if code != exitOK || !strings.Contains(out, "incident\n") || !strings.Contains(out, ":4\n") {
		t.Fatalf("exit %d: %q", code, out)
	}
}

// Text written by agents and sources reaches the operator's terminal.
func TestTextOutputEscapesControlCharacters(t *testing.T) {
	hostile := "ok\x1b[2J\nfake  line\u202e\tend"
	var out bytes.Buffer
	v := map[string]any{"text": hostile, "list": []string{hostile}, "rows": []map[string]any{{"id": 1, "text": hostile}}}
	if err := printText(&out, v); err != nil {
		t.Fatal(err)
	}
	if err := printTable(&out, []string{"A"}, [][]string{{hostile}}); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); strings.ContainsAny(s, "\x1b\t\u202e") || strings.Contains(s, "\nfake") || strings.Count(s, `ok\u001b[2J\nfake  line\u202e\tend`) != 4 {
		t.Fatalf("%q", s)
	}
}

func TestPrintTextKeepsOrderAndShowsEverything(t *testing.T) {
	v := struct {
		Zeta  string         `json:"zeta"`
		Alpha int            `json:"alpha"`
		Empty string         `json:"empty"`
		None  []int          `json:"none"`
		Null  *int           `json:"null"`
		Map   map[string]any `json:"map"`
		Rows  []struct {
			ID   int      `json:"id"`
			Tags []string `json:"tags"`
		} `json:"rows"`
	}{Zeta: "z", Alpha: 12345678901, None: []int{}, Map: map[string]any{"b": true}}
	v.Rows = append(v.Rows, struct {
		ID   int      `json:"id"`
		Tags []string `json:"tags"`
	}{7, []string{"x", "y"}})
	var out bytes.Buffer
	if err := printText(&out, v); err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(out.String()) {
		got = append(got, strings.Join(strings.Fields(line), " "))
	}
	want := []string{"zeta z", "alpha 12345678901", "empty -", "none none", "null -", "map.b true", "rows[1]", "id 7", "tags x, y"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q", got)
	}
}

func TestVersionAndValidateAsJSON(t *testing.T) {
	code, out, _ := execute(t, "version", "--format", "json")
	var v versionInfo
	if err := json.Unmarshal([]byte(out), &v); err != nil || code != exitOK || v.Version != "dev" || v.Go == "" {
		t.Fatalf("%d %v %q", code, err, out)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("---\ntype: Note\ntitle: T\nx-akf-valid-until: tomorrow-ish\n---\n\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := execute(t, "validate", dir, "--format", "json")
	var report validateView
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("%v %q", err, out)
	}
	if code != exitFailure || report.Valid || len(report.Diagnostics) == 0 || !strings.Contains(errOut, "validation failed") {
		t.Fatalf("%d %+v %q", code, report, errOut)
	}
}

func TestReadGapReportRefusesWhatItWouldDrop(t *testing.T) {
	for name, body := range map[string]string{
		"unknown field": `{"title":"x"}`,
		"two values":    `{} {}`,
		"not JSON":      `summary: x`,
		"too large":     `{"summary":"` + strings.Repeat("x", maxGapReport) + `"}`,
	} {
		cmd := &cobra.Command{}
		cmd.SetIn(strings.NewReader(body))
		if _, err := readGapReport(cmd, "-"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader(`{"summary":"x"}`))
	if report, err := readGapReport(cmd, "-"); err != nil || report.Summary != "x" {
		t.Fatalf("%+v %v", report, err)
	}
}

// docs/cli-reference.md is generated from the command tree, so it cannot
// describe a flag that does not exist. Regenerate it with
// go test ./cmd/kfactory -run TestReferenceIsCurrent -update.
func TestReferenceIsCurrent(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "cli-reference.md")
	want := reference(newRoot())
	if *updateReference {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatal("docs/cli-reference.md is out of date: run go test ./cmd/kfactory -run TestReferenceIsCurrent -update")
	}
}

func reference(root *cobra.Command) string {
	var b strings.Builder
	b.WriteString("# CLI reference\n\n<!-- Generated by TestReferenceIsCurrent in cmd/kfactory. Do not edit. -->\n\n")
	b.WriteString("Every `kfactory` command and flag, generated from the binary's own help. ")
	b.WriteString("Task-oriented steps are in the [runbooks](runbooks/README.md) and settings in the [operations guide](operations-guide.md).\n\n")
	b.WriteString(root.Long + "\n\n## Global flags\n\n```text\n" + strings.TrimRight(root.PersistentFlags().FlagUsages(), "\n") + "\n```\n\n")
	b.WriteString("Shell completion: `kfactory completion bash|zsh|fish|powershell --help` says how to load it.\n\n## Commands\n\n")
	b.WriteString("| Command | What it does |\n|---|---|\n")
	walk(root, func(cmd *cobra.Command) {
		if cmd != root && !cmd.HasSubCommands() {
			fmt.Fprintf(&b, "| [`%s`](#%s) | %s |\n", cmd.CommandPath(), strings.ReplaceAll(cmd.CommandPath(), " ", "-"), cell(cmd.Short))
		}
	})
	walk(root, func(cmd *cobra.Command) {
		if cmd == root {
			return
		}
		fmt.Fprintf(&b, "\n### %s\n\n", cmd.CommandPath())
		text := cmd.Long
		if text == "" {
			text = cmd.Short + "."
		}
		if cmd.HasSubCommands() {
			b.WriteString("```text\n" + text + "\n```\n")
			return
		}
		b.WriteString("```text\n" + text + "\n\nUsage:\n  " + cmd.UseLine() + "\n")
		if cmd.Example != "" {
			b.WriteString("\nExamples:\n" + cmd.Example + "\n")
		}
		if flags := cmd.LocalNonPersistentFlags().FlagUsages(); flags != "" {
			b.WriteString("\nFlags:\n" + strings.TrimRight(flags, "\n") + "\n")
		}
		b.WriteString("```\n")
	})
	return b.String()
}

func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }

// A release run that fails still names the sources that did not sync.
func TestIndexPrintsSourceProblemsOfAFailedRun(t *testing.T) {
	var out bytes.Buffer
	view := indexView{OperationID: "op", Run: &indexRun{SourceProblems: []sourceProblem{{"docs", "failed", "credential-unavailable"}}}}
	if err := view.print(&out); err != nil || out.String() != "pending op\nsource docs failed: credential-unavailable\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}
