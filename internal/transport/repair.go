package transport

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// trailingComma matches a comma left before a closing brace or bracket.
var trailingComma = compiled(`,\s*([}\]])`)

// RepairArguments repairs truncated, trailing-comma, or control-character-laced tool call JSON arguments,
// falling back to "{}" if unrepairable, and logs each repair.
func RepairArguments(raw, tool string) string {
	return repair(raw, tool, true)
}

// repair implements RepairArguments with optional warning logging while preserving original numbers and keys.
func repair(raw, tool string, warn bool) string {
	say := func(format string, args ...any) {
		if warn {
			log.Warn().Msgf(format, args...)
		}
	}
	tool = cmp.Or(tool, "?")
	stripped := strings.TrimSpace(raw)
	switch stripped {
	case "":
		say("Sanitized empty tool_call arguments for %s", tool)
		return "{}"
	case "None":
		say("Sanitized Python-None tool_call arguments for %s", tool)
		return "{}"
	}
	if escaped := escapeControls(stripped); json.Valid([]byte(escaped)) {
		var compact bytes.Buffer
		if json.Compact(&compact, []byte(escaped)) == nil {
			if compact.String() != stripped {
				say("Repaired unescaped control chars in tool_call arguments for %s", tool)
			}
			return compact.String()
		}
	}
	fixed := trailingComma().ReplaceAllString(stripped, "$1")
	if balanced, ok := rebalance(fixed); ok && balanced != "" {
		fixed = balanced
	}
	for range 50 {
		excessBrace := strings.HasSuffix(fixed, "}") && strings.Count(fixed, "}") > strings.Count(fixed, "{")
		excessBracket := strings.HasSuffix(fixed, "]") && strings.Count(fixed, "]") > strings.Count(fixed, "[")
		if json.Valid([]byte(fixed)) || !excessBrace && !excessBracket {
			break
		}
		fixed = fixed[:len(fixed)-1]
	}
	if json.Valid([]byte(fixed)) {
		say("Repaired malformed tool_call arguments for %s: %s → %s", tool, strs.Head(stripped, 80), strs.Head(fixed, 80))
		return fixed
	}
	if escaped := escapeControls(fixed); escaped != fixed && json.Valid([]byte(escaped)) {
		say("Repaired control-char-laced tool_call arguments for %s: %s → %s", tool, strs.Head(stripped, 80), strs.Head(escaped, 80))
		return escaped
	}
	say("Unrepairable tool_call arguments for %s, replaced with empty object (was: %s)", tool, strs.Head(stripped, 100_000))
	return "{}"
}

// repairedCalls returns messages with invalid tool call arguments repaired via repair,
// cloning only modified messages so stored message slices remain unchanged.
func repairedCalls(messages []*sessionsv1.Message, warn bool) ([]*sessionsv1.Message, bool) {
	var out []*sessionsv1.Message
	for i, message := range messages {
		var copied *sessionsv1.Message
		for j, call := range message.GetToolCalls() {
			if json.Valid([]byte(call.GetArguments())) {
				continue
			}
			if copied == nil {
				copied = proto.Clone(message).(*sessionsv1.Message)
			}
			copied.ToolCalls[j].Arguments = repair(call.GetArguments(), call.GetName(), warn)
		}
		if copied == nil {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		out[i] = copied
	}
	if out == nil {
		return messages, false
	}
	return out, true
}

// Exact decodes a single JSON value from data into into using UseNumber to preserve integer precision.
func Exact(data []byte, into any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(into) != nil {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

// ExactFields restores exact json.Number values from raw data into decoded for all fields matching field.
func ExactFields(decoded any, data []byte, field string) {
	if !bytes.Contains(data, []byte(strconv.Quote(field))) {
		return
	}
	var exact any
	if Exact(data, &exact) {
		exactUnder(decoded, exact, field)
	}
}

// exactUnder recursively copies exact field values from from into into.
func exactUnder(into, from any, field string) {
	switch node := into.(type) {
	case map[string]any:
		source, _ := from.(map[string]any)
		for key, value := range node {
			if held, ok := source[key]; ok && key == field {
				node[key] = held
			} else if ok {
				exactUnder(value, held, field)
			}
		}
	case []any:
		source, _ := from.([]any)
		if len(source) != len(node) {
			return
		}
		for i := range node {
			exactUnder(node[i], source[i], field)
		}
	}
}

// escapeControls escapes raw ASCII control characters inside JSON string literals.
func escapeControls(raw string) string {
	var out strings.Builder
	inString := false
	r := []rune(raw)
	for i := 0; i < len(r); i++ {
		ch := r[i]
		if inString && ch == '\\' && i+1 < len(r) {
			out.WriteRune(ch)
			out.WriteRune(r[i+1])
			i++
			continue
		}
		if ch == '"' {
			inString = !inString
		}
		if inString && ch < 0x20 {
			fmt.Fprintf(&out, "\\u%04x", ch)
		} else {
			out.WriteRune(ch)
		}
	}
	return out.String()
}

// closers maps each JSON opening bracket to its closing bracket.
var closers = sync.OnceValue(func() map[byte]byte { return map[byte]byte{'{': '}', '[': ']'} })

// rebalance closes unclosed JSON objects and arrays, returning false if raw ends inside a string literal.
func rebalance(raw string) (string, bool) {
	closing := closers()
	var out strings.Builder
	var stack []byte
	inString := false
	b := []byte(raw)
	for i := 0; i < len(b); i++ {
		ch := b[i]
		switch {
		case inString && ch == '\\':
			out.WriteByte(ch)
			if i+1 < len(b) {
				out.WriteByte(b[i+1])
			}
			i++
			continue
		case inString && ch == '"':
			inString = false
		case inString:
		case ch == '"':
			inString = true
		case ch == '{' || ch == '[':
			stack = append(stack, ch)
		case ch == '}' || ch == ']':
			open := false
			for _, o := range stack {
				open = open || closing[o] == ch
			}
			if open {
				for closing[stack[len(stack)-1]] != ch {
					out.WriteByte(closing[stack[len(stack)-1]])
					stack = stack[:len(stack)-1]
				}
				stack = stack[:len(stack)-1]
			}
		}
		out.WriteByte(ch)
	}
	if inString {
		return "", false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		out.WriteByte(closing[stack[i]])
	}
	return out.String(), true
}
