package tools

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

var pointerIndex = lazyRegexp(`^(0|[1-9][0-9]*)$`)

// coerce normalizes tool arguments against the JSON schema: restoring sanitized property names,
// parsing stringified numbers/booleans/arrays/objects/nulls, and wrapping scalar values for array fields.
// It works on a copy decoded with exact numbers, so integers beyond 2^53 keep every digit when the arguments are re-encoded.
func coerce(call *Call, parameters map[string]any) error {
	properties, _ := parameters["properties"].(map[string]any)
	if len(call.Args) == 0 || len(properties) == 0 {
		return nil
	}
	var args map[string]any
	if err := decodeExact(cmp.Or(call.RawArgs, "{}"), &args); err != nil {
		return fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	changed := restore(args, parameters, parameters, 0)
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		property, _ := resolveRef(properties[key], parameters, nil).(map[string]any)
		if property == nil {
			continue
		}
		if value, ok := coerceArg(call.Name, key, args[key], property, parameters); ok {
			args[key], changed = value, true
		}
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	call.RawArgs, call.Args = string(raw), nil
	return json.Unmarshal(raw, &call.Args)
}

// errTrailing reports JSON text that continues after its first complete value.
var errTrailing = errors.New("extra data after the JSON value")

// decodeExact parses one JSON value from text into into, keeping numbers as json.Number and refusing trailing data.
func decodeExact(text string, into any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errTrailing
	}
	return nil
}

// restore recursively renames schema-sanitized keys back to their declared property names when not already present.
func restore(args map[string]any, node any, root map[string]any, depth int) bool {
	resolved, _ := resolveRef(node, root, nil).(map[string]any)
	if resolved == nil || depth > 32 {
		return false
	}
	props, _ := resolved["properties"].(map[string]any)
	if len(props) == 0 {
		return false
	}
	changed := false
	for declared, sent := range schema.Renames(props) {
		value, named := args[sent]
		if _, kept := args[declared]; named && !kept {
			args[declared] = value
			delete(args, sent)
			changed = true
		}
	}
	for key, value := range args {
		sub, _ := resolveRef(props[key], root, nil).(map[string]any)
		if sub == nil {
			continue
		}
		switch v := value.(type) {
		case map[string]any:
			changed = restore(v, sub, root, depth+1) || changed
		case []any:
			for _, item := range v {
				if inner, ok := item.(map[string]any); ok {
					changed = restore(inner, sub["items"], root, depth+1) || changed
				}
			}
		}
	}
	return changed
}

// coerceArg converts value to match schema when possible, returning the converted value and whether it changed.
func coerceArg(tool, key string, value any, schema, root map[string]any) (any, bool) {
	expected := schema["type"]
	if emptyType(expected) {
		expected = unionTypes(schema, root)
	}
	_, isList := value.([]any)
	if expected == "array" && value != nil && !isList {
		if text, ok := value.(string); ok {
			if parsed, ok := coerceValue(text, expected, schema); ok {
				return parsed, true
			}
			if strings.HasPrefix(strings.TrimSpace(text), "[") {
				log.Warn().Str("tool", tool).Str("argument", key).
					Msg("tool argument looks like an unparseable JSON array, wrapping it in a single-item list")
			}
		}
		log.Debug().Str("tool", tool).Str("argument", key).Msg("wrapped a bare tool argument in a single-item list")
		return []any{value}, true
	}
	text, isText := value.(string)
	if !isText {
		_, isObject := value.(map[string]any)
		if expected == "array" && isList || expected == "object" && isObject {
			return normalizeNested(value, schema, root)
		}
		return value, false
	}
	if emptyType(expected) && !allowsNull(schema) {
		return value, false
	}
	parsed, ok := coerceValue(text, expected, schema)
	if !ok {
		return value, false
	}
	switch parsed.(type) {
	case []any, map[string]any:
		if normalized, changed := normalizeNested(parsed, schema, root); changed {
			return normalized, true
		}
	}
	return parsed, true
}

// unionTypes desugars a type-less anyOf/oneOf property into the equivalent type list, so anyOf[X, Y] coerces exactly like
// type: [X, Y]. It returns nil, leaving the value alone, when a branch has no plain type (a nested union or an unresolvable $ref)
// or a branch accepts a string, since the string is then already valid.
func unionTypes(schema, root map[string]any) any {
	for _, union := range []string{"anyOf", "oneOf"} {
		branches, _ := schema[union].([]any)
		if len(branches) == 0 {
			continue
		}
		var types []any
		for _, branch := range branches {
			resolved, _ := resolveRef(branch, root, nil).(map[string]any)
			kind, ok := resolved["type"].(string)
			if !ok || kind == "string" {
				return nil
			}
			if !slices.Contains(types, any(kind)) {
				types = append(types, kind)
			}
		}
		if len(types) == 1 {
			return types[0]
		}
		return types
	}
	return nil
}

// emptyType reports whether a schema type value names no type at all.
func emptyType(expected any) bool {
	switch t := expected.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	}
	return false
}

// coerceValue parses text into the expected JSON schema type, or returns false if incompatible.
func coerceValue(text string, expected any, schema map[string]any) (any, bool) {
	if allowsNull(schema) && strings.ToLower(strings.TrimSpace(text)) == "null" {
		return nil, true
	}
	switch t := expected.(type) {
	case []any:
		for _, candidate := range t {
			if value, ok := coerceValue(text, candidate, schema); ok {
				return value, true
			}
		}
	case string:
		switch t {
		case "integer":
			return number(text, true)
		case "number":
			return number(text, false)
		case "boolean":
			switch strings.ToLower(strings.TrimSpace(text)) {
			case "true":
				return true, true
			case "false":
				return false, true
			}
		case "array":
			var list []any
			if err := decodeExact(text, &list); err == nil && list != nil {
				return list, true
			}
			log.Debug().Msg("a tool argument string did not parse as the JSON array its schema expects")
		case "object":
			var object map[string]any
			if err := decodeExact(text, &object); err == nil && object != nil {
				return object, true
			}
			log.Debug().Msg("a tool argument string did not parse as the JSON object its schema expects")
		case "null":
			if strings.ToLower(strings.TrimSpace(text)) == "null" {
				return nil, true
			}
		}
	}
	return text, false
}

// number parses a numeric string the way Python's int() and float() read it (surrounding whitespace, digit-grouping underscores and
// Unicode decimal digits allowed), rejecting NaN, infinities and, for integers, fractional values. Integer literals parse exactly, and
// a float literal that lands on an integer ("1e3", "2.0") becomes that integer only when the literal spells it exactly, so ids beyond
// 2^53 never pass through a rounding float.
func number(text string, integer bool) (any, bool) {
	if n, err := jsonx.PyInt(text); err == nil {
		return wireInteger(n), true
	}
	f, err := jsonx.PyFloat(text)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return text, false
	}
	if math.Trunc(f) == f {
		if n, ok := exactInteger(text); ok {
			return wireInteger(n), true
		}
	}
	if integer {
		return text, false
	}
	return f, true
}

// wireInteger returns n as int64 when it fits, otherwise as a json.Number holding every digit.
func wireInteger(n *big.Int) any {
	if n.IsInt64() {
		return n.Int64()
	}
	return json.Number(n.String())
}

// Largest positive decimal exponent shift exactInteger expands; a finite float64 never needs more.
const integerShift = 400

// exactInteger returns the integer a decimal float literal spells exactly, or false when the literal names a fraction.
func exactInteger(text string) (*big.Int, bool) {
	t, ok := asciiNumeral(text)
	if !ok {
		return nil, false
	}
	negative := false
	if t != "" && (t[0] == '+' || t[0] == '-') {
		negative, t = t[0] == '-', t[1:]
	}
	mantissa, exponent, _ := strings.Cut(strings.ToLower(t), "e")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return new(big.Int), true
	}
	shift := 0
	if exponent != "" {
		e, err := strconv.Atoi(exponent)
		if err != nil {
			return nil, false
		}
		shift = e
	}
	shift -= len(fraction)
	switch {
	case shift < 0:
		if len(digits)-len(strings.TrimRight(digits, "0")) < -shift {
			return nil, false
		}
		digits = digits[:len(digits)+shift]
	case shift > integerShift:
		return nil, false
	default:
		digits += strings.Repeat("0", shift)
	}
	n, ok := new(big.Int).SetString(cmp.Or(digits, "0"), 10)
	if !ok {
		return nil, false
	}
	if negative {
		n.Neg(n)
	}
	return n, true
}

// asciiNumeral trims whitespace, drops digit-grouping underscores and maps Unicode decimal digits to ASCII.
func asciiNumeral(text string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.TrimSpace(text) {
		switch {
		case r == '_':
		case r < utf8.RuneSelf:
			b.WriteRune(r)
		default:
			digit, ok := decimalDigit(r)
			if !ok {
				return "", false
			}
			b.WriteByte('0' + digit)
		}
	}
	return b.String(), true
}

// decimalDigit returns the value of a Unicode decimal digit. Unicode assigns decimal digits in contiguous runs of ten that start
// at zero, so the value is the distance from the start of the run modulo ten.
func decimalDigit(r rune) (byte, bool) {
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	start := r
	for unicode.Is(unicode.Nd, start-1) {
		start--
	}
	return byte((r - start) % 10), true
}

// allowsNull reports whether schema permits null values.
func allowsNull(schema map[string]any) bool {
	switch t := schema["type"].(type) {
	case string:
		if t == "null" {
			return true
		}
	case []any:
		if slices.Contains(t, any("null")) {
			return true
		}
	}
	if nullable, _ := schema["nullable"].(bool); nullable {
		return true
	}
	for _, union := range []string{"anyOf", "oneOf"} {
		variants, _ := schema[union].([]any)
		for _, variant := range variants {
			if branch, ok := variant.(map[string]any); ok && branch["type"] == "null" {
				return true
			}
		}
	}
	return false
}

// accepts reports whether schema or any union branch accepts the given JSON type.
func accepts(schema any, kind string, root map[string]any, depth int) bool {
	resolved, _ := resolveRef(schema, root, nil).(map[string]any)
	if resolved == nil || depth > 32 {
		return false
	}
	switch t := resolved["type"].(type) {
	case string:
		if t == kind {
			return true
		}
	case []any:
		if slices.Contains(t, any(kind)) {
			return true
		}
	}
	for _, union := range []string{"anyOf", "oneOf", "allOf"} {
		branches, _ := resolved[union].([]any)
		for _, branch := range branches {
			if accepts(branch, kind, root, depth+1) {
				return true
			}
		}
	}
	return false
}

// normalizeNested recursively parses stringified JSON arrays/objects inside nested properties and array items.
func normalizeNested(value any, schema any, root map[string]any) (any, bool) {
	resolved, _ := resolveRef(schema, root, nil).(map[string]any)
	if resolved == nil {
		return value, false
	}
	changed := false
	if text, ok := value.(string); ok {
		trimmed := strings.TrimSpace(text)
		wantList, wantObject := accepts(resolved, "array", root, 0), accepts(resolved, "object", root, 0)
		if !(wantList && strings.HasPrefix(trimmed, "[") || wantObject && strings.HasPrefix(trimmed, "{")) {
			return value, false
		}
		var parsed any
		if decodeExact(trimmed, &parsed) != nil {
			return value, false
		}
		_, isList := parsed.([]any)
		_, isObject := parsed.(map[string]any)
		if !(isList && wantList || isObject && wantObject) {
			return value, false
		}
		value, changed = parsed, true
	}
	switch v := value.(type) {
	case []any:
		items, ok := resolved["items"].(map[string]any)
		if !ok {
			return value, changed
		}
		out := slices.Clone(v)
		nested := false
		for i, item := range v {
			var c bool
			out[i], c = normalizeNested(item, items, root)
			nested = nested || c
		}
		if nested {
			return out, true
		}
	case map[string]any:
		properties, ok := resolved["properties"].(map[string]any)
		if !ok {
			return value, changed
		}
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = item
		}
		nested := false
		for k, property := range properties {
			item, has := v[k]
			if _, ok := property.(map[string]any); !has || !ok {
				continue
			}
			var c bool
			out[k], c = normalizeNested(item, property, root)
			nested = nested || c
		}
		if nested {
			return out, true
		}
	}
	return value, changed
}

// resolveRef resolves local JSON Pointer $ref targets against root while preserving sibling keys from the referencing schema.
func resolveRef(schema any, root map[string]any, seen map[string]bool) any {
	m, ok := schema.(map[string]any)
	if !ok || root == nil {
		return schema
	}
	ref, ok := m["$ref"].(string)
	if !ok || !strings.HasPrefix(ref, "#") || seen[ref] {
		return schema
	}
	pointer, err := url.PathUnescape(ref[1:])
	if err != nil {
		pointer = ref[1:]
	}
	if pointer != "" && !strings.HasPrefix(pointer, "/") {
		return schema
	}
	var target any = root
	if pointer != "" {
		indexPattern := pointerIndex()
		for _, token := range strings.Split(pointer, "/")[1:] {
			if badEscape(token) {
				return schema
			}
			token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
			switch t := target.(type) {
			case map[string]any:
				next, ok := t[token]
				if !ok {
					return schema
				}
				target = next
			case []any:
				if !indexPattern.MatchString(token) {
					return schema
				}
				index, err := strconv.Atoi(token)
				if err != nil || index >= len(t) {
					return schema
				}
				target = t[index]
			default:
				return schema
			}
		}
	}
	if _, ok := target.(map[string]any); !ok {
		return schema
	}
	next := map[string]bool{ref: true}
	for k := range seen {
		next[k] = true
	}
	resolved, ok := resolveRef(target, root, next).(map[string]any)
	if !ok {
		return resolved
	}
	combined := make(map[string]any, len(resolved)+len(m))
	for k, v := range resolved {
		combined[k] = v
	}
	for k, v := range m {
		if _, has := combined[k]; !has && k != "$ref" {
			combined[k] = v
		}
	}
	return combined
}

// badEscape reports whether token contains an unescaped '~' not followed by '0' or '1'.
func badEscape(token string) bool {
	for i := 0; i < len(token); i++ {
		if token[i] == '~' && (i+1 >= len(token) || token[i+1] != '0' && token[i+1] != '1') {
			return true
		}
	}
	return false
}
