package dataaccess_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 32-E: validation is metadata only. The package that parses and validates
// contracts, and the curator file that synthesizes them, import nothing that
// can open a connection, run a process, query a database or load code. This is
// a structural guarantee that no contract is ever executed, whatever it holds.
func Test32ENoExecutionSurface(t *testing.T) {
	forbidden := []string{"net", "net/http", "net/rpc", "os/exec", "database/sql", "plugin", "syscall", "unsafe", "reflect",
		"github.com/jackc/pgx", "go.temporal.io", "google.golang.org/grpc", "github.com/segmentio/kafka-go"}
	dirs := []string{".", "../../curator"}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if dir != "." && name != "dataaccess.go" {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range file.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				for _, bad := range forbidden {
					if path == bad || strings.HasPrefix(path, bad+"/") {
						t.Errorf("%s/%s imports %s", dir, name, path)
					}
				}
			}
		}
	}
}
