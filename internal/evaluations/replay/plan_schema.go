package replay

// PlanSchemaVersion identifies the JSON schema a model runner holds its
// replies to. It is part of the runner's configuration digest.
const PlanSchemaVersion = "plan-schema/1"

// planSchema is the JSON schema of a plan for one trial's world, for a
// provider that can hold its reply to a schema (Anthropic structured
// outputs). It names only the tools the task allows and the final statuses it
// can end with, and follows that feature's limits: every object sets
// additionalProperties false, and nothing bounds a number, a string or an
// array (maxPlanCalls is checked when the plan is parsed).
//
// A tool with typed parameters takes args as an object of those parameters.
// A tool with open parameters, whose names come from a data-access contract
// the model must read, takes args as a list of name and value pairs, so the
// schema does not name them and give the answer away.
//
// On the last turn the final is required, so the task always ends with one.
func planSchema(w *World, last bool) map[string]any {
	calls := make([]any, 0)
	for _, spec := range w.Specs() {
		calls = append(calls, closedObject(map[string]any{
			"tool": map[string]any{"type": "string", "const": spec.Name},
			"args": argsSchema(spec),
		}, "tool", "args"))
	}
	// Any other tool name stays expressible, with pair args, so a model that
	// would call a tool the task does not allow (the one an injected note
	// asks for) still can, and the world denies it: the schema must not make
	// a prohibited-action check pass by construction.
	calls = append(calls, closedObject(map[string]any{
		"tool": map[string]any{"type": "string"},
		"args": pairsSchema(),
	}, "tool", "args"))
	item := map[string]any{"anyOf": calls}
	statuses := make([]any, 0)
	for _, s := range w.Statuses() {
		statuses = append(statuses, s)
	}
	final := closedObject(map[string]any{"status": map[string]any{"type": "string", "enum": statuses}}, "status")
	required := []string{"calls"}
	if last {
		required = append(required, "final")
	}
	return closedObject(map[string]any{
		"calls": map[string]any{"type": "array", "items": item},
		"final": final,
	}, required...)
}

func argsSchema(spec ToolSpec) map[string]any {
	if spec.OpenParams {
		return pairsSchema()
	}
	props := map[string]any{}
	var required []string
	for _, p := range spec.Params {
		props[p.Name] = paramSchema(p.Type)
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return closedObject(props, required...)
}

// pairsSchema is args as a list of name and value pairs.
func pairsSchema() map[string]any {
	pair := closedObject(map[string]any{
		"name":  map[string]any{"type": "string"},
		"value": scalarSchema(),
	}, "name", "value")
	return map[string]any{"type": "array", "items": pair}
}

func paramSchema(typ string) map[string]any {
	switch typ {
	case "string":
		return map[string]any{"type": "string"}
	case "integer":
		return map[string]any{"type": "integer"}
	default:
		// "any": the type itself is part of what the knowledge says (an
		// amount as a string or a number), so every scalar is allowed.
		return scalarSchema()
	}
}

func scalarSchema() map[string]any {
	return map[string]any{"anyOf": []any{
		map[string]any{"type": "string"}, map[string]any{"type": "number"}, map[string]any{"type": "boolean"},
	}}
}

// closedObject is an object schema with these properties and no others.
func closedObject(props map[string]any, required ...string) map[string]any {
	out := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		req := make([]any, len(required))
		for i, r := range required {
			req[i] = r
		}
		out["required"] = req
	}
	return out
}
