package toolsearch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Call represents a parsed tool invocation with its name and compact JSON object arguments.
type Call struct {
	Name      string
	Arguments string
}

// Calls parses tool_call arguments into an ordered slice of Call values or returns a model-facing error string.
func Calls(raw string) ([]Call, string) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lenient(strings.TrimSpace(raw))), &top); err != nil || top == nil {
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
		text = lenient(text)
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
			return nil, fmt.Sprintf("tool_call cannot invoke '%s' because it is a bridge tool", called)
		}
		arguments := bytes.TrimSpace(entry["arguments"])
		if json.Unmarshal(arguments, &text) == nil {
			if strings.TrimSpace(text) == "" {
				arguments = nil
			} else if trimmed := lenient(strings.TrimSpace(text)); !json.Valid([]byte(trimmed)) {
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

// lenient escapes raw control characters inside the string literals of JSON text, so a payload a model sent with literal newlines or
// tabs in long string values parses the way a non-strict JSON reader takes it. Text outside string literals is left alone.
func lenient(text string) string {
	if !strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 }) {
		return text
	}
	var b strings.Builder
	quoted, escaped := false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case !quoted:
			quoted = c == '"'
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"':
			quoted = false
		case c < 0x20:
			switch c {
			case '\n':
				b.WriteString(`\n`)
			case '\t':
				b.WriteString(`\t`)
			case '\r':
				b.WriteString(`\r`)
			default:
				fmt.Fprintf(&b, `\u%04x`, c)
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// empty reports whether value is absent or JSON null.
func empty(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) == 0 || string(trimmed) == "null"
}

// orNull returns value, or JSON null if value is empty.
func orNull(value json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(value)) == 0 {
		return json.RawMessage("null")
	}
	return value
}

// name extracts a tool name from a JSON string or nonzero number, returning "" otherwise.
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

// reason returns err's message without the "json: " prefix.
func reason(err error) string {
	if err == nil {
		return "unexpected end of JSON input"
	}
	return strings.TrimPrefix(err.Error(), "json: ")
}
