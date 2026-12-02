package toolsearch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// One tool a tool_call runs: its name and its arguments as a JSON object, every number as the model wrote it
type Call struct {
	Name      string
	Arguments string
}

// What the arguments of a tool_call run, in their order: its calls, a JSON text of them, or the single name and arguments of the shape
// before calls; a blank arguments is an object of none. Else why they can't run, as the model reads it
func Calls(raw string) ([]Call, string) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &top); err != nil || top == nil {
		return nil, "tool_call requires 'calls' (an array of {name, arguments})"
	}
	listed := top["calls"]
	if empty(listed) {
		if name(top["name"]) == "" {
			return nil, "tool_call requires 'calls' (an array of {name, arguments})"
		}
		single, _ := json.Marshal(map[string]json.RawMessage{"name": top["name"], "arguments": orNull(top["arguments"])})
		listed = json.RawMessage("[" + string(single) + "]")
	}
	var text string
	if json.Unmarshal(listed, &text) == nil {
		if !json.Valid([]byte(text)) {
			var probe any
			err := json.Unmarshal([]byte(text), &probe)
			return nil, fmt.Sprintf("tool_call 'calls' is not valid JSON: %s", reason(err))
		}
		listed = json.RawMessage(text)
	}
	if trimmed := bytes.TrimSpace(listed); len(trimmed) > 0 && trimmed[0] == '{' {
		listed = json.RawMessage("[" + string(trimmed) + "]")
	}
	var items []json.RawMessage
	if json.Unmarshal(listed, &items) != nil || len(items) == 0 {
		return nil, "tool_call 'calls' must be a non-empty array of {name, arguments}"
	}
	calls := make([]Call, 0, len(items))
	for i, item := range items {
		var entry map[string]json.RawMessage
		if trimmed := bytes.TrimSpace(item); len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(item, &entry) != nil {
			return nil, fmt.Sprintf("tool_call calls[%d] must be an object with 'name' and 'arguments'", i)
		}
		called := name(entry["name"])
		if called == "" {
			return nil, fmt.Sprintf("tool_call calls[%d] requires a 'name'", i)
		}
		if Bridge(called) {
			return nil, fmt.Sprintf("tool_call cannot invoke '%s' (it is itself a bridge tool)", called)
		}
		arguments := bytes.TrimSpace(entry["arguments"])
		if json.Unmarshal(arguments, &text) == nil {
			if strings.TrimSpace(text) == "" {
				arguments = nil
			} else if trimmed := strings.TrimSpace(text); !json.Valid([]byte(trimmed)) {
				var probe any
				err := json.Unmarshal([]byte(trimmed), &probe)
				return nil, fmt.Sprintf("tool_call calls[%d].arguments is not valid JSON: %s", i, reason(err))
			} else {
				arguments = []byte(trimmed)
			}
		}
		if empty(arguments) {
			arguments = []byte("{}")
		}
		if arguments[0] != '{' {
			return nil, fmt.Sprintf("tool_call calls[%d].arguments must be an object", i)
		}
		var compact bytes.Buffer
		if json.Compact(&compact, arguments) != nil {
			return nil, fmt.Sprintf("tool_call calls[%d].arguments must be an object", i)
		}
		calls = append(calls, Call{Name: called, Arguments: compact.String()})
	}
	return calls, ""
}

// Whether a JSON value is absent or null
func empty(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// The value, null when absent
func orNull(value json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(value)) == 0 {
		return json.RawMessage("null")
	}
	return value
}

// Name a JSON value gives a tool: text trimmed, a number other than zero as written, nothing for any other value
func name(value json.RawMessage) string {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if json.Unmarshal(trimmed, &number) == nil {
		if f, err := number.Float64(); err == nil && f != 0 {
			return number.String()
		}
	}
	return ""
}

// What a JSON decoder said of a text, without the prefix that names the package
func reason(err error) string {
	if err == nil {
		return "unexpected end of JSON input"
	}
	return strings.TrimPrefix(err.Error(), "json: ")
}
