package redact

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Maximum JSON tree recursion depth before replacing deeper subtrees with WalkMarker to prevent stack exhaustion.
const WalkDepth = 320

// WalkMarker replaces subtrees deeper than WalkDepth.
const WalkMarker = "[redacted: nesting limit]"

// Unverified replaces a payload if structured redaction fails to stabilize after fallback masking.
const Unverified = "[redaction-unverified]"

// Replacement string for fully masked scalar values.
const structuredMask = "***"

// Python's default sys.set_int_max_str_digits limit; longer integers are masked directly.
const numberDigits = 4300

// Structured redacts secrets in a JSON-compatible payload while preserving its structure, failing closed.
// Strings are redacted as JSON fields under their keys, numbers are checked under credential keys or stored secrets,
// and output is returned only if re-redacting its serialized form leaves it unchanged (falling back to full value masking or Unverified).
func Structured(profile string, payload any) any {
	return structured(payload, func(text string) string { return Text(profile, text, Mode{Force: true}) },
		func(text string) string { return Text(profile, text, Mode{Off: true}) })
}

// structured runs Structured with explicit field-redaction and stored-secret callbacks; panics propagate (fail closed).
func structured(payload any, redact, held func(text string) string) any {
	walked := walkValue(payload, nil, nil, false, 0, redact, held)
	if walkSettled(walked, redact) {
		return walked
	}
	masked := walkValue(payload, nil, nil, true, 0, redact, held)
	if walkSettled(masked, redact) {
		return masked
	}
	switch walked.(type) {
	case map[string]any:
		return map[string]any{"_redaction": Unverified}
	case []any:
		return []any{Unverified}
	}
	return Unverified
}

// walkValue recursively redacts objects, lists, strings, numbers, and non-JSON values up to WalkDepth.
// List items inherit the singular credential key unless the key is a token-ID list like stop_tokens.
func walkValue(value any, key, numberKey *string, hard bool, depth int, redact, held func(string) string) any {
	if depth >= WalkDepth {
		return WalkMarker
	}
	switch v := jsonShaped(value).(type) {
	case nil:
		return nil
	case bool:
		return v
	case string:
		if hard {
			return structuredMask
		}
		return leafMasked(v, key, redact)
	case unshaped:
		if hard {
			return structuredMask
		}
		return leafMasked(string(v), key, redact)
	case map[string]any:
		if v == nil {
			return v
		}
		out := make(map[string]any, len(v))
		for _, name := range slices.Sorted(maps.Keys(v)) {
			item := jsonShaped(v[name])
			safe := leafMasked(name, nil, redact)
			itemKey := &safe
			if _, list := item.([]any); list {
				itemKey = listItemKey(safe)
			}
			out[safe] = walkValue(item, &safe, itemKey, hard, depth+1, redact, held)
		}
		return out
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = walkValue(item, nil, numberKey, hard, depth+1, redact, held)
		}
		return out
	default:
		literal, _ := numberLiteral(v)
		return numberMasked(v, literal, numberKey, redact, held)
	}
}

// unshaped wraps a value without a JSON representation using its fallback text form.
type unshaped string

// jsonShaped normalizes value to JSON primitives, marshaling and re-decoding structs or falling back to unshaped text.
func jsonShaped(value any) any {
	switch value.(type) {
	case nil, bool, string, map[string]any, []any, unshaped:
		return value
	}
	if _, ok := numberLiteral(value); ok {
		return value
	}
	data, err := json.Marshal(value)
	if err != nil {
		return unshaped(unshapedText(value))
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var plain any
	if decoder.Decode(&plain) != nil {
		return unshaped(unshapedText(value))
	}
	return plain
}

// unshapedText extracts a fallback string via fmt.Stringer, error, or Go type name.
func unshapedText(value any) string {
	switch v := value.(type) {
	case fmt.Stringer:
		return v.String()
	case error:
		return v.Error()
	}
	return fmt.Sprintf("%T", value)
}

// Valid JSON number pattern.
var jsonNumber = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// numberLiteral formats numeric types to match Python json.dumps / repr (e.g., 8080.0, 1e+16, Infinity, NaN).
func numberLiteral(value any) (string, bool) {
	switch v := value.(type) {
	case json.Number:
		literal := string(v)
		if !jsonNumber.MatchString(literal) {
			return "", false
		}
		if !strings.ContainsAny(literal, ".eE") {
			if literal == "-0" {
				return "0", true
			}
			return literal, true
		}
		f, _ := strconv.ParseFloat(literal, 64)
		return floatLiteral(f, 64), true
	case float64:
		return floatLiteral(v, 64), true
	case float32:
		return floatLiteral(float64(v), 32), true
	case int:
		return strconv.FormatInt(int64(v), 10), true
	case int8:
		return strconv.FormatInt(int64(v), 10), true
	case int16:
		return strconv.FormatInt(int64(v), 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint:
		return strconv.FormatUint(uint64(v), 10), true
	case uint8:
		return strconv.FormatUint(uint64(v), 10), true
	case uint16:
		return strconv.FormatUint(uint64(v), 10), true
	case uint32:
		return strconv.FormatUint(uint64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case uintptr:
		return strconv.FormatUint(uint64(v), 10), true
	}
	return "", false
}

// floatLiteral formats float64 matching Python repr (scientific notation for exponents <-4 or >=16, ".0" for whole numbers,
// and JSON keywords for NaN and infinities).
func floatLiteral(f float64, bits int) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, bits), "e")
	if power, _ := strconv.Atoi(exponent); power < -4 || power >= 16 {
		sign := "+"
		if power < 0 {
			sign, power = "-", -power
		}
		return fmt.Sprintf("%se%s%02d", mantissa, sign, power)
	}
	plain := strconv.FormatFloat(f, 'f', -1, bits)
	if !strings.Contains(plain, ".") {
		plain += ".0"
	}
	return plain
}

// numberMasked masks oversized integers, numbers under credential keys, and numbers matching profile-stored secrets.
func numberMasked(value any, literal string, key *string, redact, held func(string) string) any {
	if integerDigits(literal) > numberDigits {
		return structuredMask
	}
	if !(key != nil && numericSecret(*key)) && held(literal) == literal {
		return value
	}
	field := literal
	if key != nil {
		field = `"` + jsonText(*key, false) + `": ` + literal
	}
	if redact(field) == field {
		return value
	}
	return structuredMask
}

// integerDigits returns the digit count of an integer literal, or 0 for floats/exponents.
func integerDigits(literal string) int {
	digits := strings.TrimPrefix(literal, "-")
	if strings.ContainsAny(digits, ".eE") {
		return 0
	}
	return len(digits)
}

// listItemKey returns the singular key name for plural credential lists (e.g., api_keys -> api_key),
// excluding token-ID lists like stop_tokens.
func listItemKey(key string) *string {
	if !strings.HasSuffix(key, "s") && !strings.HasSuffix(key, "S") {
		return &key
	}
	singular := key[:len(key)-1]
	if strings.HasSuffix(strings.ToLower(singular), "token") || !numericSecret(singular) {
		return &key
	}
	return &singular
}

// leafMasked redacts a string as a JSON field under key (up to 4 fixpoint passes), returning structuredMask if JSON structure breaks.
func leafMasked(value string, key *string, redact func(string) string) string {
	prefix := ""
	if key != nil {
		prefix = `"` + jsonText(*key, false) + `": `
	}
	redacted := prefix + `"` + jsonText(value, false) + `"`
	for range 4 {
		before := redacted
		if redacted = redact(redacted); redacted == before {
			break
		}
	}
	tail, ok := strings.CutPrefix(redacted, prefix)
	if !ok {
		return structuredMask
	}
	var lifted any
	if json.Unmarshal([]byte(tail), &lifted) != nil {
		return structuredMask
	}
	text, ok := lifted.(string)
	if !ok {
		return structuredMask
	}
	return text
}

// walkSettled reports whether redact leaves the Python-style JSON serialization of payload unchanged.
func walkSettled(payload any, redact func(string) string) bool {
	serialized := pyDumps(payload)
	return redact(serialized) == serialized
}

// pyDumps serializes payload in Python json.dumps style (", " and ": " separators, sorted keys).
func pyDumps(payload any) string {
	var b strings.Builder
	pyDump(&b, payload)
	return b.String()
}

// pyDump writes a single value in pyDumps format.
func pyDump(b *strings.Builder, value any) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case string:
		b.WriteString(`"` + jsonText(v, false) + `"`)
	case unshaped:
		b.WriteString(`"` + jsonText(string(v), false) + `"`)
	case map[string]any:
		b.WriteByte('{')
		for i, name := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(`"` + jsonText(name, false) + `": `)
			pyDump(b, v[name])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteString(", ")
			}
			pyDump(b, item)
		}
		b.WriteByte(']')
	default:
		if literal, ok := numberLiteral(v); ok {
			b.WriteString(literal)
			return
		}
		pyDump(b, jsonShaped(v))
	}
}
