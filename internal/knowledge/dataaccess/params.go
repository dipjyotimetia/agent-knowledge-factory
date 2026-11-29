package dataaccess

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// Bounds of the parameter schema subset.
const (
	maxSchemaDepth      = 4
	maxSchemaNodes      = 200
	maxSchemaProperties = 24
	maxEnumValues       = 32
	maxStringLength     = 1024
	maxArrayItems       = 100
	maxSchemaText       = 200
)

var schemaTypes = map[string]bool{"string": true, "integer": true, "number": true, "boolean": true, "array": true, "object": true}

// allowedKeywords are the only JSON Schema keywords a parameter schema may
// use. Anything else, including $ref, default, const, pattern and every
// combinator, is refused: the subset has to be checkable without a general
// schema engine and must not hide a value or an unbounded shape.
var allowedKeywords = map[string]bool{
	"type": true, "description": true, "enum": true, "minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"format": true, "items": true, "minItems": true, "maxItems": true, "properties": true, "required": true,
	"additionalProperties": true,
}

var allowedFormats = map[string]bool{"date": true, "date-time": true, "uuid": true}

var propertyNameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

var enumValueRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

type schemaCheck struct {
	nodes    int
	findings []Finding
}

// ValidateParameterSchema checks a parameter schema against the bounded
// subset. The root must be an object that forbids additional properties, so
// a caller can only pass the named, typed parameters.
func ValidateParameterSchema(schema map[string]any) []Finding {
	c := &schemaCheck{}
	base := FrontmatterKey + ".access.parameter_schema"
	if len(schema) == 0 {
		return []Finding{errf("invalid-parameter-schema", base, "parameter_schema is required")}
	}
	c.node(schema, base, 0, true)
	return c.findings
}

func (c *schemaCheck) add(code, path, format string, args ...any) {
	c.findings = append(c.findings, errf(code, path, format, args...))
}

func (c *schemaCheck) node(n map[string]any, path string, depth int, root bool) {
	c.nodes++
	if c.nodes > maxSchemaNodes {
		if c.nodes == maxSchemaNodes+1 {
			c.add("schema-size", path, "the schema has more than %d nodes", maxSchemaNodes)
		}
		return
	}
	if depth >= maxSchemaDepth {
		c.add("schema-depth", path, "the schema is nested deeper than %d levels", maxSchemaDepth)
		return
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowedKeywords[k] {
			name := "?"
			if safeName.MatchString(k) || (strings.HasPrefix(k, "$") && safeName.MatchString(k[1:])) {
				name = k
			}
			c.add("schema-keyword", path+"."+name, "the keyword is outside the allowed subset")
		}
	}
	typ, _ := n["type"].(string)
	if !schemaTypes[typ] {
		c.add("schema-type", path+".type", "type must be one of string, integer, number, boolean, array or object")
		return
	}
	if root && typ != "object" {
		c.add("schema-type", path+".type", "the root of a parameter schema must be an object")
	}
	if d, ok := n["description"]; ok {
		s, isStr := d.(string)
		switch {
		case !isStr || len(s) > maxSchemaText:
			c.add("schema-description", path+".description", "description must be a string of at most %d bytes", maxSchemaText)
		default:
			if code := scanText(s); code != "" {
				c.add(code, path+".description", "the description holds content a contract must not carry")
			}
		}
	}
	switch typ {
	case "object":
		c.object(n, path, depth)
	case "array":
		c.array(n, path, depth)
	case "string":
		c.str(n, path)
	case "integer", "number":
		c.number(n, path)
	case "boolean":
		c.only(n, path, "type", "description")
	}
}

func (c *schemaCheck) only(n map[string]any, path string, allowed ...string) {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		if allowedKeywords[k] && !ok[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		c.add("schema-keyword", path+"."+k, "the keyword does not apply to this type")
	}
}

func (c *schemaCheck) object(n map[string]any, path string, depth int) {
	c.only(n, path, "type", "description", "properties", "required", "additionalProperties")
	if ap, ok := n["additionalProperties"].(bool); !ok || ap {
		c.add("schema-additional-properties", path+".additionalProperties", "an object must set additionalProperties to false")
	}
	props, ok := n["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		c.add("schema-properties", path+".properties", "an object needs at least one named property")
		return
	}
	if len(props) > maxSchemaProperties {
		c.add("schema-size", path+".properties", "an object has more than %d properties", maxSchemaProperties)
		return
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child := path + ".properties." + name
		switch {
		case !propertyNameRE.MatchString(name):
			c.add("schema-property-name", path+".properties.?", "a property name is not a plain identifier")
			continue
		case freeFormName(name):
			c.add("free-form-parameter", child, "a parameter must not carry a query, command, address or credential")
			continue
		case rowKeys[strings.ToLower(name)]:
			c.add("raw-rows", child, "a parameter must not stand for data rows")
			continue
		}
		sub, ok := props[name].(map[string]any)
		if !ok {
			c.add("schema-type", child, "a property schema must be a mapping")
			continue
		}
		c.node(sub, child, depth+1, false)
	}
	if raw, present := n["required"]; present {
		list, ok := raw.([]any)
		if !ok {
			c.add("schema-required", path+".required", "required must be a list of property names")
			return
		}
		seen := map[string]bool{}
		for _, item := range list {
			name, ok := item.(string)
			if !ok || props[name] == nil || seen[name] {
				c.add("schema-required", path+".required", "required must list each defined property once")
				return
			}
			seen[name] = true
		}
	}
}

func (c *schemaCheck) array(n map[string]any, path string, depth int) {
	c.only(n, path, "type", "description", "items", "minItems", "maxItems")
	maxItems, ok := intValue(n["maxItems"])
	if !ok || maxItems < 1 || maxItems > maxArrayItems {
		c.add("schema-bound", path+".maxItems", "an array must set maxItems between 1 and %d", maxArrayItems)
	}
	if minItems, ok := intValue(n["minItems"]); n["minItems"] != nil && (!ok || minItems < 0 || minItems > maxItems) {
		c.add("schema-bound", path+".minItems", "minItems must be between 0 and maxItems")
	}
	items, ok := n["items"].(map[string]any)
	if !ok {
		c.add("schema-type", path+".items", "an array needs one items schema")
		return
	}
	if t, _ := items["type"].(string); t == "array" || t == "object" {
		c.add("schema-type", path+".items.type", "array items must be scalar")
		return
	}
	c.node(items, path+".items", depth+1, false)
}

func (c *schemaCheck) str(n map[string]any, path string) {
	c.only(n, path, "type", "description", "enum", "minLength", "maxLength", "format")
	for _, k := range []string{"minLength", "maxLength"} {
		if v, present := n[k]; present {
			iv, ok := intValue(v)
			if !ok || iv < 0 || iv > maxStringLength {
				c.add("schema-bound", path+"."+k, "%s must be between 0 and %d", k, maxStringLength)
			}
		}
	}
	if f, present := n["format"]; present {
		if s, ok := f.(string); !ok || !allowedFormats[s] {
			c.add("schema-format", path+".format", "format must be date, date-time or uuid")
		}
	}
	c.enum(n, path)
}

func (c *schemaCheck) number(n map[string]any, path string) {
	c.only(n, path, "type", "description", "enum", "minimum", "maximum")
	for _, k := range []string{"minimum", "maximum"} {
		if v, present := n[k]; present {
			f, ok := numberValue(v)
			if !ok || math.Abs(f) > 1e12 {
				c.add("schema-bound", path+"."+k, "%s must be a number of reasonable size", k)
			}
		}
	}
	if raw, present := n["enum"]; present {
		list, ok := raw.([]any)
		if !ok || len(list) == 0 || len(list) > maxEnumValues {
			c.add("schema-enum", path+".enum", "enum must list between 1 and %d values", maxEnumValues)
			return
		}
		for _, item := range list {
			if f, ok := numberValue(item); !ok || math.Abs(f) > 1e6 {
				c.add("schema-enum", path+".enum", "a numeric enum value is not a small number")
				return
			}
		}
	}
}

// enum accepts short identifier-like values only. A value that looks like a
// record (an account number, an address) is a customer literal.
func (c *schemaCheck) enum(n map[string]any, path string) {
	raw, present := n["enum"]
	if !present {
		return
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 || len(list) > maxEnumValues {
		c.add("schema-enum", path+".enum", "enum must list between 1 and %d values", maxEnumValues)
		return
	}
	for _, item := range list {
		s, ok := item.(string)
		if !ok || !enumValueRE.MatchString(s) {
			c.add("schema-enum", path+".enum", "an enum value is not a short identifier")
			return
		}
		if code := scanText(s); code != "" {
			c.add(code, path+".enum", "an enum value holds content a contract must not carry")
			return
		}
	}
}

func intValue(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e9 {
			return int(t), true
		}
	}
	return 0, false
}

func numberValue(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case float64:
		return t, !math.IsNaN(t) && !math.IsInf(t, 0)
	}
	return 0, false
}

// PropertyNames lists the parameter names of a validated schema, sorted. It
// is for display and for evidence grounding.
func PropertyNames(schema map[string]any) []string {
	var out []string
	var walk func(m map[string]any)
	walk = func(m map[string]any) {
		props, _ := m["properties"].(map[string]any)
		for name, sub := range props {
			out = append(out, name)
			if s, ok := sub.(map[string]any); ok {
				walk(s)
			}
		}
		if items, ok := m["items"].(map[string]any); ok {
			walk(items)
		}
	}
	walk(schema)
	sort.Strings(out)
	return out
}
