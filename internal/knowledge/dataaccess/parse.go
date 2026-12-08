package dataaccess

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// Parse limits. They bound hostile frontmatter before any field is read.
const (
	maxNodes       = 1500
	maxDepth       = 16
	maxStringBytes = 2048
	maxContractLen = 32 << 10
)

const dateLayout = "2006-01-02"

var rootKeys = []string{"schema_version", "id", "domain", "owner", "provider", "source_ref", "access", "freshness",
	"validation", "scope", "classification", "sources", "last_reviewed", "review_due", "limitations", "examples"}

var keySets = map[string][]string{
	"source_ref": {"connection_id", "resource_id"},
	"access":     {"tool", "mode", "auth_ref", "required_permissions", "operation", "parameter_schema"},
	"freshness":  {"strategy", "max_age_seconds"},
	"validation": {"contract_ref", "revision", "contract_digest", "checks"},
	"examples[]": {"name", "parameters"},
}

// safeName reports whether a document key is safe to echo in a finding path.
var safeName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// Parse converts the raw frontmatter value of data_access into a typed
// Contract. It rejects unknown fields and wrong types and bounds size and
// depth. It does not judge values: Validate does. The raw value is what the
// okf package keeps in Concept.Extensions.
func Parse(raw any) (Contract, []Finding) {
	var st walk
	generic, ok := st.normalize(raw, 0)
	if !ok {
		return Contract{}, st.findings
	}
	root, isMap := generic.(map[string]any)
	if !isMap {
		return Contract{}, []Finding{errf("invalid-type", "", "data_access must be a mapping")}
	}
	encoded, err := json.Marshal(root)
	if err != nil || len(encoded) > maxContractLen {
		return Contract{}, []Finding{errf("size-limit", "", "data_access is larger than %d bytes", maxContractLen)}
	}
	var out []Finding
	out = append(out, unknownKeys(root, rootKeys, FrontmatterKey)...)
	for name, allowed := range keySets {
		if name == "examples[]" {
			continue
		}
		if child, ok := root[name].(map[string]any); ok {
			out = append(out, unknownKeys(child, allowed, FrontmatterKey+"."+name)...)
		}
	}
	if list, ok := root["examples"].([]any); ok {
		for i, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, unknownKeys(m, keySets["examples[]"], fmt.Sprintf("%s.examples[%d]", FrontmatterKey, i))...)
			}
		}
	}
	if len(out) > 0 {
		return Contract{}, out
	}
	var c Contract
	if err := json.Unmarshal(encoded, &c); err != nil {
		return Contract{}, []Finding{errf("invalid-type", "", "a field has the wrong type: %s", typeError(err))}
	}
	return c, nil
}

func typeError(err error) string {
	if ute, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		field := ute.Field
		if !pathSafe(field) {
			field = "?"
		}
		return field + " expects " + ute.Type.String()
	}
	return "invalid structure"
}

var pathRE = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{0,200}$`)

func pathSafe(p string) bool { return pathRE.MatchString(p) }

func unknownKeys(m map[string]any, allowed []string, path string) []Finding {
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []Finding
	for _, k := range keys {
		if ok[k] {
			continue
		}
		name := "?"
		if safeName.MatchString(k) {
			name = k
		}
		out = append(out, errf("unknown-field", path+"."+name, "the field is not part of the contract schema"))
	}
	return out
}

// walk converts YAML-decoded values to JSON-compatible ones within bounds.
type walk struct {
	nodes    int
	findings []Finding
}

func (w *walk) fail(code, format string, args ...any) (any, bool) {
	w.findings = append(w.findings, errf(code, "", format, args...))
	return nil, false
}

func (w *walk) normalize(v any, depth int) (any, bool) {
	w.nodes++
	if w.nodes > maxNodes {
		return w.fail("size-limit", "data_access has more than %d nodes", maxNodes)
	}
	if depth > maxDepth {
		return w.fail("size-limit", "data_access is nested deeper than %d levels", maxDepth)
	}
	switch t := v.(type) {
	case nil:
		return nil, true
	case string:
		if len(t) > maxStringBytes {
			return w.fail("size-limit", "a string is longer than %d bytes", maxStringBytes)
		}
		return t, true
	case bool, int, int64, uint64, float64:
		return t, true
	case time.Time:
		if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
			return t.UTC().Format(dateLayout), true
		}
		return t.UTC().Format(time.RFC3339), true
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			n, ok := w.normalize(item, depth+1)
			if !ok {
				return nil, false
			}
			out = append(out, n)
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			n, ok := w.normalize(item, depth+1)
			if !ok {
				return nil, false
			}
			out[k] = n
		}
		return out, true
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			key, ok := k.(string)
			if !ok {
				return w.fail("invalid-type", "a mapping key is not a string")
			}
			n, ok := w.normalize(item, depth+1)
			if !ok {
				return nil, false
			}
			out[key] = n
		}
		return out, true
	default:
		return w.fail("invalid-type", "a value has an unsupported type")
	}
}

func errf(code, path, format string, args ...any) Finding {
	if path != "" && !pathSafe(path) {
		path = FrontmatterKey
	}
	return Finding{Code: code, Path: path, Severity: SeverityError, Message: fmt.Sprintf(format, args...)}
}

func warnf(code, path, format string, args ...any) Finding {
	f := errf(code, path, format, args...)
	f.Severity = SeverityWarning
	return f
}
