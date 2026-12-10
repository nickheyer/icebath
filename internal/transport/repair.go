package transport

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var trailingComma = regexp.MustCompile(`,\s*([}\]])`)

// Arguments of a tool call fixed when they were cut short, carry a trailing comma or raw control characters; {} when nothing fixes them.
// Each repair is logged
func RepairArguments(raw, tool string) string {
	return repair(raw, tool, true)
}

// repair is RepairArguments, logging its repairs when warn is set. Arguments that read as JSON only once their raw control characters are
// escaped keep every key, value and number as written and lose only the space between tokens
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
	fixed := trailingComma.ReplaceAllString(stripped, "$1")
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

// repairedCalls returns the messages with the arguments of every tool call that are no JSON repaired as RepairArguments repairs them: the
// messages given when every call's arguments are JSON, otherwise a copy holding a copy of each message it repaired, so what is stored never
// changes. warn logs each repair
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

// Exact decodes data as one JSON value into into with each number kept as written, so a large whole number of a tool call's input, or of
// a reply part kept for replay, goes back to the provider as the model wrote it. false when data is no JSON or holds more than one value
func Exact(data []byte, into any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(into) != nil {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

// ExactFields puts back, into a value decoded from data the usual way, every value held under the field named, at any depth, as data has
// it with each number kept as written: a reply's tool inputs keep the numbers the model wrote while the rest of the reply reads as usual
func ExactFields(decoded any, data []byte, field string) {
	if !bytes.Contains(data, []byte(strconv.Quote(field))) {
		return
	}
	var exact any
	if Exact(data, &exact) {
		exactUnder(decoded, exact, field)
	}
}

// exactUnder walks into and from side by side, putting from's value of each field named into into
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

// Raw control characters inside JSON strings written as unicode escapes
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

var closers = map[byte]byte{'{': '}', '[': ']'}

// JSON cut short with its open structures closed in order, false when it ends inside a string
func rebalance(raw string) (string, bool) {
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
				open = open || closers[o] == ch
			}
			if open {
				for closers[stack[len(stack)-1]] != ch {
					out.WriteByte(closers[stack[len(stack)-1]])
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
		out.WriteByte(closers[stack[i]])
	}
	return out.String(), true
}
