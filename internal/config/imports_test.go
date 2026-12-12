package config

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/dipjyotimetia/agent-knowledge-factory/"

// leafImports are the only packages of this module config may import. Each is
// a leaf: it imports no package of this module outside this list.
var leafImports = []string{"internal/domain", "internal/secretref", "sdk/go/akfsource"}

// thirdPartyImports are the only modules outside the standard library config
// may import.
var thirdPartyImports = []string{"go.yaml.in/yaml/v3"}

// config is a leaf package: every domain package reads it, so anything config
// imports is linked into all of them. It must not reach the database driver or
// a domain package. Build a domain type from config in internal/runtime or in
// the domain package itself.
func TestConfigImportsOnlyLeafPackages(t *testing.T) {
	check := func(dir string, allowed func(string) bool) {
		t.Helper()
		for path := range nonTestImports(t, dir) {
			if !allowed(path) {
				t.Errorf("%s imports %s", dir, path)
			}
		}
	}
	inModule := func(path string) bool { return strings.HasPrefix(path, module) }
	isLeaf := func(path string) bool {
		for _, leaf := range leafImports {
			if path == module+leaf {
				return true
			}
		}
		return false
	}
	stdlib := func(path string) bool { return !strings.Contains(strings.SplitN(path, "/", 2)[0], ".") }
	check(".", func(path string) bool {
		if inModule(path) {
			return isLeaf(path)
		}
		for _, mod := range thirdPartyImports {
			if path == mod || strings.HasPrefix(path, mod+"/") {
				return true
			}
		}
		return stdlib(path)
	})
	// A leaf may import other leaves and anything outside this module.
	for _, leaf := range leafImports {
		check(filepath.Join("..", "..", filepath.FromSlash(leaf)), func(path string) bool {
			return !inModule(path) || isLeaf(path)
		})
	}
}

// nonTestImports returns the import paths of the non-test Go files in dir.
func nonTestImports(t *testing.T, dir string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	files := 0
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files++
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			out[path] = true
		}
	}
	if files == 0 {
		t.Fatalf("no Go files in %s", dir)
	}
	return out
}
