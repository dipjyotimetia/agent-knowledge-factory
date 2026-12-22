package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"go.yaml.in/yaml/v3"
)

const specPath = "../../schemas/openapi.yaml"

// registeredRoutes reads the "METHOD /path" patterns this package registers
// on a ServeMux, from the source and from routePolicies, so a new route cannot be added without the
// spec noticing. The catch-all "/v1/" mount carries no method and is skipped.
func registeredRoutes(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			pattern, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				return true
			}
			routes[strings.ToUpper(method)+" "+path] = true
			return true
		})
	}
	// Protected /v1 routes are registered in a loop over routePolicies, so
	// their patterns are not string literals at a Handle call.
	for pattern := range routePolicies {
		routes[pattern] = true
	}
	return routes
}

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("openapi.yaml: %v", err)
	}
	return spec
}

var httpMethods = map[string]bool{"get": true, "put": true, "post": true, "delete": true, "patch": true, "head": true, "options": true}

func specRoutes(t *testing.T, spec map[string]any) map[string]bool {
	t.Helper()
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("openapi.yaml has no paths")
	}
	routes := map[string]bool{}
	for path, item := range paths {
		ops, _ := item.(map[string]any)
		for method := range ops {
			if httpMethods[method] {
				routes[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	return routes
}

// Every route the server registers is in the spec, and the spec lists no
// route the server does not serve.
func TestOpenAPICoversEveryRoute(t *testing.T) {
	code := registeredRoutes(t)
	if len(code) < 25 {
		t.Fatalf("found only %d routes in source; the route scan is broken", len(code))
	}
	spec := specRoutes(t, loadSpec(t))
	var missing, extra []string
	for r := range code {
		if !spec[r] {
			missing = append(missing, r)
		}
	}
	for r := range spec {
		if !code[r] {
			extra = append(extra, r)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)
	if len(missing) > 0 {
		t.Errorf("routes missing from schemas/openapi.yaml: %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("schemas/openapi.yaml lists routes the server does not register: %v", extra)
	}
}

// Every protected operation (a /v1 route behind the bearer middleware)
// documents the answers every such route can give whatever its handler does:
// 401 (no or a bad credential), 403 (role, or workspace_refused), 429 (the
// per-actor quota or in-flight bound) and 503 (auth_unavailable, timeout). The
// unauthenticated webhook routes document their 429 too.
func TestOpenAPIProtectedOperationsDocumentSharedErrors(t *testing.T) {
	spec := loadSpec(t)
	checked := 0
	for path, item := range spec["paths"].(map[string]any) {
		if !strings.HasPrefix(path, "/v1/") {
			continue
		}
		for method, raw := range item.(map[string]any) {
			if !httpMethods[method] {
				continue
			}
			op := raw.(map[string]any)
			responses, _ := op["responses"].(map[string]any)
			want := []string{"401", "403", "429", "503"}
			if _, own := op["security"]; own {
				// A webhook: its signature is the credential.
				want = []string{"429"}
			}
			for _, code := range want {
				if _, ok := responses[code]; !ok {
					t.Errorf("%s %s does not document %s", strings.ToUpper(method), path, code)
				}
			}
			checked++
		}
	}
	if checked < 25 {
		t.Fatalf("checked only %d operations", checked)
	}
}

func TestOpenAPIStructure(t *testing.T) {
	spec := loadSpec(t)
	if v, _ := spec["openapi"].(string); !strings.HasPrefix(v, "3.1") {
		t.Fatalf("openapi version %q, want 3.1.x", v)
	}
	// The error shape requires the coded fields and has no "error" field.
	errSchema := dig(t, spec, "#/components/schemas/Error")
	required := map[string]bool{}
	for _, f := range errSchema["required"].([]any) {
		required[f.(string)] = true
	}
	for _, f := range []string{"code", "message", "request_id"} {
		if !required[f] {
			t.Errorf("Error schema does not require %q", f)
		}
	}
	if required["error"] {
		t.Error(`Error schema requires the removed "error" field`)
	}
	if props, _ := errSchema["properties"].(map[string]any); props["error"] != nil {
		t.Error(`Error schema still lists the removed "error" field`)
	}
	// Every reference resolves: local ones in the spec, file ones to an
	// existing schema in schemas/ and its JSON pointer.
	walkRefs(spec, func(ref string) {
		file, pointer, _ := strings.Cut(ref, "#")
		if file == "" {
			dig(t, spec, "#"+pointer)
			return
		}
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(specPath), file))
		if err != nil {
			t.Errorf("$ref %s: %v", ref, err)
			return
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Errorf("$ref %s: %v", ref, err)
			return
		}
		if pointer != "" {
			dig(t, doc, "#"+pointer)
		}
	})
	// Every templated path segment has a path parameter.
	params := regexp.MustCompile(`\{([a-z_]+)\}`)
	for path, item := range spec["paths"].(map[string]any) {
		for method, op := range item.(map[string]any) {
			if !httpMethods[method] {
				continue
			}
			declared := map[string]bool{}
			list, _ := op.(map[string]any)["parameters"].([]any)
			for _, p := range list {
				pm := p.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					pm = dig(t, spec, ref)
				}
				if pm["in"] == "path" {
					declared[pm["name"].(string)] = true
				}
			}
			for _, m := range params.FindAllStringSubmatch(path, -1) {
				if !declared[m[1]] {
					t.Errorf("%s %s: path parameter %q is not declared", method, path, m[1])
				}
			}
		}
	}
}

// A live error from the server matches the documented Error shape.
func TestOpenAPIErrorShapeMatchesServer(t *testing.T) {
	srv := New(Deps{})
	rec := httptest.NewRecorder()
	apicontract.Wrap(t, srv.Handler()).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	spec := loadSpec(t)
	for _, f := range dig(t, spec, "#/components/schemas/Error")["required"].([]any) {
		if s, _ := body[f.(string)].(string); s == "" {
			t.Errorf("error body %v lacks %q", body, f)
		}
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(body["code"].(string)) {
		t.Errorf("code %q", body["code"])
	}
}

func dig(t *testing.T, doc map[string]any, ref string) map[string]any {
	t.Helper()
	cur := any(doc)
	for part := range strings.SplitSeq(strings.TrimPrefix(ref, "#/"), "/") {
		if part == "" {
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("$ref %s does not resolve", ref)
		}
		cur, ok = m[part]
		if !ok {
			t.Fatalf("$ref %s does not resolve at %q", ref, part)
		}
	}
	out, ok := cur.(map[string]any)
	if !ok {
		t.Fatalf("$ref %s is not an object", ref)
	}
	return out
}

func walkRefs(node any, fn func(string)) {
	switch v := node.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			fn(ref)
		}
		for _, child := range v {
			walkRefs(child, fn)
		}
	case []any:
		for _, child := range v {
			walkRefs(child, fn)
		}
	}
}

// Every operation follows the same conventions, so a client written for one
// route works for the next: a unique camelCase operationId, a summary and a
// declared tag; a body limit that answers 413; a workspace_id parameter on
// each protected route; and one paging shape on each list.
func TestOpenAPIOperationConventions(t *testing.T) {
	spec := loadSpec(t)
	tags := map[string]bool{}
	for _, raw := range spec["tags"].([]any) {
		tag := raw.(map[string]any)
		if tag["description"] == nil {
			t.Errorf("tag %v has no description", tag["name"])
		}
		tags[tag["name"].(string)] = true
	}
	operationID := regexp.MustCompile(`^(get|list|search|submit|report|receive|decide|classify|dismiss)[A-Z][A-Za-z]*$`)
	seen := map[string]string{}
	lists := 0
	for path, item := range spec["paths"].(map[string]any) {
		for method, raw := range item.(map[string]any) {
			if !httpMethods[method] {
				continue
			}
			name := strings.ToUpper(method) + " " + path
			op := raw.(map[string]any)
			id, _ := op["operationId"].(string)
			if !operationID.MatchString(id) {
				t.Errorf("%s: operationId %q is not a verb and a noun", name, id)
			}
			if other := seen[id]; other != "" {
				t.Errorf("%s and %s share the operationId %q", name, other, id)
			}
			seen[id] = name
			if s, _ := op["summary"].(string); s == "" {
				t.Errorf("%s has no summary", name)
			}
			used, _ := op["tags"].([]any)
			if len(used) != 1 || !tags[used[0].(string)] {
				t.Errorf("%s: tags %v, want one declared tag", name, used)
			}
			responses := op["responses"].(map[string]any)
			if op["requestBody"] != nil {
				for _, code := range []string{"400", "413"} {
					if responses[code] == nil {
						t.Errorf("%s takes a body and does not document %s", name, code)
					}
				}
			}
			params := map[string]map[string]any{}
			list, _ := op["parameters"].([]any)
			for _, p := range list {
				param := p.(map[string]any)
				if ref, ok := param["$ref"].(string); ok {
					param = dig(t, spec, ref)
				}
				params[param["name"].(string)] = param
			}
			if _, protected := routePolicies[name]; protected && params["workspace_id"] == nil {
				t.Errorf("%s does not document workspace_id, which every protected route checks", name)
			}
			if !strings.HasPrefix(id, "list") {
				continue
			}
			lists++
			if params["cursor"] == nil || params["limit"] == nil {
				t.Errorf("%s is a list without cursor and limit", name)
				continue
			}
			limit := params["limit"]["schema"].(map[string]any)
			if limit["minimum"] != 1 || limit["maximum"] == nil || limit["default"] == nil {
				t.Errorf("%s: limit %v needs minimum 1, a maximum and a default", name, limit)
			}
			page := schemaOf(t, spec, responses["200"])
			parts, _ := page["allOf"].([]any)
			paged := slices.ContainsFunc(append(parts, page), func(part any) bool {
				props, _ := part.(map[string]any)["properties"].(map[string]any)
				return props["next_cursor"] != nil
			})
			if !paged {
				t.Errorf("%s: the page has no next_cursor", name)
			}
		}
	}
	if len(seen) < 25 || lists < 7 {
		t.Fatalf("checked only %d operations and %d lists", len(seen), lists)
	}
}

// A schema says what an object holds, and an array is empty, never null, so a
// client can range over it without a check.
func TestOpenAPISchemasAreTyped(t *testing.T) {
	var walk func(at string, node any)
	walk = func(at string, node any) {
		switch v := node.(type) {
		case map[string]any:
			if v["type"] == "object" && !hasAny(v, "properties", "additionalProperties", "allOf", "oneOf", "anyOf") {
				t.Errorf("%s is an object with no declared fields", at)
			}
			if types, ok := v["type"].([]any); ok && slices.Contains(types, any("array")) && slices.Contains(types, any("null")) {
				t.Errorf("%s is an array that may be null", at)
			}
			for key, child := range v {
				if child == nil {
					t.Errorf("%s/%s has no value: an unquoted comma ends a description in a flow mapping", at, key)
				}
				walk(at+"/"+key, child)
			}
		case []any:
			for i, child := range v {
				walk(at+"/"+strconv.Itoa(i), child)
			}
		}
	}
	walk("#", loadSpec(t))
}

func hasAny(m map[string]any, keys ...string) bool {
	return slices.ContainsFunc(keys, func(k string) bool { return m[k] != nil })
}

func schemaOf(t *testing.T, spec map[string]any, response any) map[string]any {
	t.Helper()
	content := response.(map[string]any)["content"].(map[string]any)
	schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
	ref, ok := schema["$ref"].(string)
	if !ok {
		return schema
	}
	file, pointer, _ := strings.Cut(ref, "#")
	if file != "" {
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(specPath), file))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if pointer == "" {
			return doc
		}
		return dig(t, doc, "#"+pointer)
	}
	return dig(t, spec, "#"+pointer)
}
