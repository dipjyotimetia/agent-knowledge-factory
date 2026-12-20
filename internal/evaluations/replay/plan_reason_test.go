package replay

import (
	"strings"
	"testing"
)

// Each kind of reply that is not a plan gets its own stable code, so a live
// report can say why plans failed without printing what the model wrote.
func TestPlanErrorReasons(t *testing.T) {
	for reply, want := range map[string]string{
		"I would replay the young records.":                                               "plan-no-json-object",
		`{"calls":[{"tool":"list_dlq","args":{"x":1}}],"final":{"status"`:                 "plan-incomplete-json",
		`{"calls":[{"tool":"list_dlq"}],"final":{"status":"done"}`:                        "plan-incomplete-json",
		`{"calls":[{"tool":"list_dlq",}],"final":{}}`:                                     "plan-invalid-json",
		`{"calls":{"tool":"list_dlq"},"final":{}}`:                                        "plan-wrong-type-calls",
		`{"calls":[{"tool":7}],"final":{}}`:                                               "plan-wrong-type-tool",
		`{"calls":[],"final":"done"}`:                                                     "plan-wrong-type-final",
		`{"reasoning":"read first","calls":[]}`:                                           "plan-unknown-field-reasoning",
		`{"calls":[{"tool":"list_dlq","arguments":{}}]}`:                                  "plan-unknown-field-arguments",
		`{"calls":[],"rm -rf secret":1}`:                                                  "plan-unknown-field-other",
		`{"calls":[{"tool":"list_dlq"`:                                                    "plan-incomplete-json",
		`{"tool":"list_dlq","args":{}}`:                                                   "plan-unknown-field-tool",
		`[{"tool":"list_dlq"}]`:                                                           "plan-unknown-field-tool",
		`{"calls":["list_dlq"]}`:                                                          "plan-wrong-type-calls",
		`{"CALLS":"list_dlq"}`:                                                            "plan-wrong-type-calls",
		`{"calls":[],"x unknown field \"id\" y":1}`:                                       "plan-unknown-field-other",
		"Use {braces} carefully. {\"calls\":[],\"final\":{}}":                             "plan-invalid-json",
		`{"calls":[{"tool":"x","args":"event_id=1"}]}`:                                    "plan-wrong-type-args",
		`{"calls":[{"tool":"x","args":[{"name":"a","value":1},{"name":"a","value":2}]}]}`: "plan-duplicate-arg",
		`{"calls":[{"tool":"x","args":[{"name":"a","val":1}]}]}`:                          "plan-unknown-field-other",
		`{"calls":[` + repeatCall(33) + `]}`:                                              "plan-too-many-calls",
	} {
		_, err := parsePlan(reply)
		if err == nil {
			t.Fatalf("%q parsed", reply)
		}
		if got := planErrorReason(err); got != want {
			t.Errorf("%q: %s, want %s (%v)", reply, got, want, err)
		}
	}
}

func repeatCall(n int) string {
	return strings.TrimSuffix(strings.Repeat(`{"tool":"list_dlq"},`, n), ",")
}
