package main

import (
	"html"
	"io/fs"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

// Templates and Goldmark emit double-quoted attributes. Restrict link checks
// to generated tags: a URL in a Markdown code example is not a Pages link.
var (
	pageLink = regexp.MustCompile("<(?:a|link|img|script)\\b[^>]*\\s(?:href|src)=\"([^\"]*)\"")
	pageID   = regexp.MustCompile("<[a-zA-Z][^>]*\\sid=\"([^\"]+)\"")
)

func TestPublishedLinks(t *testing.T) {
	out := t.TempDir()
	if err := build(config{root: "..", out: out, repoURL: "https://github.com/o/r", branch: "main"}); err != nil {
		t.Fatal(err)
	}
	checkPublishedLinks(t, os.DirFS(out))
}

func checkPublishedLinks(t *testing.T, out fs.FS) {
	t.Helper()
	files := make(map[string]bool)
	ids := make(map[string]map[string]bool)
	links := make(map[string][][]string)
	err := fs.WalkDir(out, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		files[name] = true
		if path.Ext(name) != ".html" {
			return nil
		}
		data, err := fs.ReadFile(out, name)
		if err != nil {
			return err
		}
		source := string(data)
		links[name] = pageLink.FindAllStringSubmatch(source, -1)
		ids[name] = make(map[string]bool)
		for _, match := range pageID.FindAllStringSubmatch(source, -1) {
			id := html.UnescapeString(match[1])
			ids[name][id] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, refs := range links {
		for _, ref := range refs {
			raw := html.UnescapeString(ref[1])
			u, err := url.Parse(raw)
			if err != nil {
				t.Errorf("%s: invalid URL %q: %v", name, raw, err)
				continue
			}
			if u.IsAbs() || u.Host != "" {
				continue
			}
			target := name
			if u.Path != "" {
				if strings.HasPrefix(u.Path, "/") {
					t.Errorf("%s: %q must be relative to work on project Pages", name, raw)
					continue
				}
				target = path.Join(path.Dir(name), u.Path)
				if strings.HasSuffix(u.Path, "/") || target == "." {
					target = path.Join(target, "index.html")
				}
			}
			if !files[target] {
				t.Errorf("%s: %q points to missing output %s", name, raw, target)
			} else if u.Fragment != "" && path.Ext(target) == ".html" && !ids[target][u.Fragment] {
				t.Errorf("%s: %q points to missing fragment %q in %s", name, raw, u.Fragment, target)
			}
		}
	}
}
