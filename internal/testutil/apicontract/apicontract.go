// Package apicontract holds a running HTTP API to schemas/openapi.yaml. Tests
// wrap the server under test with Wrap, so every request they already make
// also checks the published contract.
package apicontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// closedSuffix names the copy of a component schema that refuses fields it
// does not declare. The published schemas stay open, so that a client accepts
// a field a later server adds; this repository's own server must declare
// every field it sends.
const closedSuffix = "__closed"

// partSuffix names the copy of a component schema that is a member of an
// allOf: open itself, since only the combination knows every field, with
// everything inside it closed.
const partSuffix = "__part"

// specURL is where the compiler finds the spec. The JSON schemas the spec
// refers to are its siblings.
const specURL = "file:///schemas/openapi.yaml"

type contract struct {
	paths    map[string]any
	doc      map[string]any
	mu       sync.Mutex
	compiler *jsonschema.Compiler
	compiled map[string]*jsonschema.Schema
}

var load = sync.OnceValues(func() (*contract, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return nil, errors.New("no caller")
	}
	root, err := os.OpenRoot(filepath.Join(filepath.Dir(file), "..", "..", "..", "schemas"))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	raw, err := root.ReadFile("openapi.yaml")
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	// Through JSON, so every number has the type the validator expects.
	asJSON, err := json.Marshal(parsed)
	if err != nil {
		return nil, err
	}
	decoded, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		return nil, err
	}
	doc, ok := decoded.(map[string]any)
	if !ok {
		return nil, errors.New("openapi.yaml is not an object")
	}
	closeResponses(doc)

	c := &contract{doc: doc, compiler: jsonschema.NewCompiler(), compiled: map[string]*jsonschema.Schema{}}
	c.paths, _ = doc["paths"].(map[string]any)
	c.compiler.DefaultDraft(jsonschema.Draft2020)
	c.compiler.AssertFormat()
	if err := c.compiler.AddResource(specURL, doc); err != nil {
		return nil, err
	}
	siblings, err := fs.Glob(root.FS(), "*.schema.json")
	if err != nil {
		return nil, err
	}
	for _, name := range siblings {
		raw, err := root.ReadFile(name)
		if err != nil {
			return nil, err
		}
		schema, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if err := c.compiler.AddResource("file:///schemas/"+name, schema); err != nil {
			return nil, err
		}
		// A schema refers to a sibling relative to its own $id.
		if id, _ := schema.(map[string]any)["$id"].(string); id != "" {
			if err := c.compiler.AddResource(id, schema); err != nil {
				return nil, err
			}
		}
	}
	return c, nil
})

// closeResponses points every response schema at closed copies.
func closeResponses(doc map[string]any) {
	components, _ := doc["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	for name, schema := range maps.Clone(schemas) {
		schemas[name+closedSuffix] = closed(schema, true)
		schemas[name+partSuffix] = closed(schema, false)
	}
	closeContent := func(response any) {
		r, _ := response.(map[string]any)
		content, _ := r["content"].(map[string]any)
		for _, media := range content {
			if m, ok := media.(map[string]any); ok {
				m["schema"] = closed(m["schema"], true)
			}
		}
	}
	responses, _ := components["responses"].(map[string]any)
	for _, r := range responses {
		closeContent(r)
	}
	paths, _ := doc["paths"].(map[string]any)
	for _, item := range paths {
		ops, _ := item.(map[string]any)
		for _, op := range ops {
			o, _ := op.(map[string]any)
			list, _ := o["responses"].(map[string]any)
			for _, r := range list {
				closeContent(r)
			}
		}
	}
}

// closed copies a schema so that no object in it accepts an undeclared field.
// A member of an allOf stays open itself (seal is false): only the whole
// combination knows every field.
func closed(node any, seal bool) any {
	schema, ok := node.(map[string]any)
	if !ok {
		return node
	}
	out := maps.Clone(schema)
	if ref, ok := out["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/schemas/") {
		name, rest, deeper := strings.Cut(strings.TrimPrefix(ref, "#/components/schemas/"), "/")
		suffix := closedSuffix
		if !seal {
			suffix = partSuffix
		}
		out["$ref"] = "#/components/schemas/" + name + suffix
		if deeper {
			out["$ref"] = "#/components/schemas/" + name + suffix + "/" + rest
		}
	}
	if props, ok := out["properties"].(map[string]any); ok {
		copied := map[string]any{}
		for name, p := range props {
			copied[name] = closed(p, true)
		}
		out["properties"] = copied
	}
	for _, key := range []string{"items", "additionalProperties"} {
		if child, ok := out[key].(map[string]any); ok {
			out[key] = closed(child, true)
		}
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if list, ok := out[key].([]any); ok {
			copied := make([]any, len(list))
			for i, member := range list {
				copied[i] = closed(member, seal)
			}
			out[key] = copied
		}
	}
	all, combined := out["allOf"].([]any)
	if combined {
		copied := make([]any, len(all))
		for i, member := range all {
			copied[i] = closed(member, false)
		}
		out["allOf"] = copied
	}
	_, props := out["properties"]
	_, extra := out["additionalProperties"]
	if seal && (props || combined) && !extra {
		out["unevaluatedProperties"] = false
	}
	return out
}

// Wrap returns h with every /healthz, /readyz and /v1 exchange checked against
// the spec:
//
//   - the status of the response is documented for the operation, and its body
//     is JSON that matches the documented schema and has no undeclared field;
//   - a request the server accepted (2xx) uses only documented query
//     parameters, with documented values, and a body the documented request
//     schema accepts, so the server is never laxer than its contract.
func Wrap(t testing.TB, h http.Handler) http.Handler {
	t.Helper()
	c, err := load()
	if err != nil {
		t.Fatalf("load the API contract: %v", err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/healthz" && path != "/readyz" && !strings.HasPrefix(path, "/v1/") {
			h.ServeHTTP(w, r)
			return
		}
		// The body is recorded as the handler reads it, not before: some
		// tests check that a request is refused without reading it.
		var sent bytes.Buffer
		if r.Body != nil {
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.TeeReader(r.Body, &sent), r.Body}
		}
		rec := httptest.NewRecorder()
		// A handler reads back what middleware set, such as the request id.
		maps.Copy(rec.Header(), w.Header())
		h.ServeHTTP(rec, r)
		for _, problem := range c.check(r, sent.Bytes(), rec) {
			t.Errorf("API contract: %s %s = %d: %s", r.Method, path, rec.Code, problem)
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func (c *contract) check(r *http.Request, sent []byte, rec *httptest.ResponseRecorder) []string {
	template, item := c.match(r.URL.Path)
	method := strings.ToLower(r.Method)
	op, _ := item[method].(map[string]any)
	if op == nil {
		// Not an operation: 401 before routing, else 404 or 405, all with the
		// one error shape.
		if rec.Code < http.StatusBadRequest {
			return []string{"the spec has no such operation"}
		}
		return c.validateBody(rec, "/components/schemas/Error"+closedSuffix)
	}
	at := "/paths/" + escape(template) + "/" + method
	responses, _ := op["responses"].(map[string]any)
	response, ok := responses[strconv.Itoa(rec.Code)].(map[string]any)
	if !ok {
		return []string{"the spec does not document this status: " + rec.Body.String()}
	}
	responseAt := at + "/responses/" + strconv.Itoa(rec.Code)
	if ref, ok := response["$ref"].(string); ok {
		responseAt = strings.TrimPrefix(ref, "#")
	}
	problems := c.validateBody(rec, responseAt+"/content/application~1json/schema")
	if rec.Code < http.StatusBadRequest {
		problems = append(problems, c.checkQuery(at, op, r)...)
		if _, ok := op["requestBody"]; ok {
			value, err := jsonschema.UnmarshalJSON(bytes.NewReader(sent))
			if err != nil {
				return append(problems, "accepted a request body that is not JSON: "+err.Error())
			}
			if err := c.validate(at+"/requestBody/content/application~1json/schema", value); err != nil && !reportsRejects(rec) {
				problems = append(problems, "accepted a request body the spec refuses: "+err.Error())
			}
		}
	}
	return problems
}

// reportsRejects reports a batch answer that says which items it refused. The
// batch itself was accepted, so its body may hold an item the spec refuses.
func reportsRejects(rec *httptest.ResponseRecorder) bool {
	var body struct {
		Counts struct {
			Rejected int `json:"rejected"`
		} `json:"counts"`
	}
	return json.Unmarshal(rec.Body.Bytes(), &body) == nil && body.Counts.Rejected > 0
}

func (c *contract) checkQuery(at string, op map[string]any, r *http.Request) []string {
	declared := map[string]string{}
	list, _ := op["parameters"].([]any)
	for i, raw := range list {
		param, _ := raw.(map[string]any)
		schemaAt := at + "/parameters/" + strconv.Itoa(i) + "/schema"
		if ref, ok := param["$ref"].(string); ok {
			name := strings.TrimPrefix(ref, "#/components/parameters/")
			components, _ := c.doc["components"].(map[string]any)
			shared, _ := components["parameters"].(map[string]any)
			param, _ = shared[name].(map[string]any)
			schemaAt = strings.TrimPrefix(ref, "#") + "/schema"
		}
		if name, _ := param["name"].(string); param["in"] == "query" {
			declared[name] = schemaAt
		}
	}
	var problems []string
	for name, values := range r.URL.Query() {
		schemaAt, ok := declared[name]
		if !ok {
			problems = append(problems, "accepted the undocumented query parameter "+name)
			continue
		}
		for _, v := range values {
			// An empty value is the same as an absent parameter.
			if v == "" {
				continue
			}
			var value any = v
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && c.validate(schemaAt, value) != nil {
				value = json.Number(strconv.FormatInt(n, 10))
			}
			if err := c.validate(schemaAt, value); err != nil {
				problems = append(problems, "accepted a query parameter the spec refuses: "+err.Error())
			}
		}
	}
	return problems
}

func (c *contract) validateBody(rec *httptest.ResponseRecorder, schemaAt string) []string {
	if media, _, err := mime.ParseMediaType(rec.Header().Get("Content-Type")); err != nil || media != "application/json" {
		return []string{fmt.Sprintf("content type %q is not application/json", rec.Header().Get("Content-Type"))}
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		return []string{"the body is not JSON: " + err.Error()}
	}
	if err := c.validate(schemaAt, value); err != nil {
		return []string{err.Error() + "\nbody: " + rec.Body.String()}
	}
	return nil
}

func (c *contract) validate(pointer string, value any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	schema := c.compiled[pointer]
	if schema == nil {
		var err error
		if schema, err = c.compiler.Compile(specURL + "#" + pointer); err != nil {
			return fmt.Errorf("the spec has no usable schema: %w", err)
		}
		c.compiled[pointer] = schema
	}
	return schema.Validate(value)
}

// match finds the path template of a request path. A literal segment wins
// over a parameter, as it does in http.ServeMux.
func (c *contract) match(path string) (string, map[string]any) {
	best, literals := "", -1
	segments := strings.Split(path, "/")
	for template := range c.paths {
		parts := strings.Split(template, "/")
		if len(parts) != len(segments) {
			continue
		}
		n := 0
		for i, part := range parts {
			switch {
			case part == segments[i]:
				n++
			case !strings.HasPrefix(part, "{") || segments[i] == "":
				n = -1
			}
			if n < 0 {
				break
			}
		}
		if n > literals {
			best, literals = template, n
		}
	}
	item, _ := c.paths[best].(map[string]any)
	return best, item
}

func escape(segment string) string {
	return strings.ReplaceAll(strings.ReplaceAll(segment, "~", "~0"), "/", "~1")
}
