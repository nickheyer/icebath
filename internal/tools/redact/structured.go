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

// How deep a walker of a JSON tree goes before it puts WalkMarker in place of what is deeper, so a tree a page or a peer controls, or one
// that holds itself, never runs out of stack on the way to the model
const WalkDepth = 320

// What stands in place of the part of a tree deeper than WalkDepth
const WalkMarker = "[redacted: nesting limit]"

// What Structured gives in place of a payload whose masking never settled, holding nothing of it
const Unverified = "[redaction-unverified]"

// What a value whose secret can't be masked apart from the rest of it becomes
const structuredMask = "***"

// Python's default bound on the digits of an int written as text: a longer number has no text form to check, so it is masked
const numberDigits = 4300

// The payload with every secret masked and its shape kept, failing closed: a payload of the data JSON decodes to, or any value JSON
// encodes, read as the JSON it encodes to. Masking a serialized document as one text can break its JSON or erase safe fields beside a
// secret, so each text is masked as a quoted JSON field under its key, a key too, and a number under a key that names a credential, or
// equal to a value held for the profile, as the text redactor masks it as a field. The result is taken only when the redactor, masking as
// a boundary that never hands back a secret does, leaves its serialized form as it is; else every text is masked whole, and if even that
// does not settle, a marker that holds nothing of the payload takes its place, in an object or a list when the payload was one
func Structured(profile string, payload any) any {
	return structured(payload, func(text string) string { return Text(profile, text, Mode{Force: true}) },
		func(text string) string { return Text(profile, text, Mode{Off: true}) })
}

// Structured with the redactor and the scrub of held values alone given. A panic of either is not recovered: no raw data is handed back
// in place of a masked payload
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

// A value walked: an object with each key masked as a keyless text and each value walked under that key, a list with each item walked
// keyless but under the number key of the list, a text masked as a field under its key, or wholly when hard, a number kept unless it is a
// credential, null and booleans kept, and anything else read as the JSON it encodes to, or as the text it reads as when it encodes to none.
// A number in a list is weighed under the singular of a plural key that names a credential, api_keys holding api_key values, but never
// under a key of token ids, such as stop_tokens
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

// A value with no JSON form, by the text it reads as
type unshaped string

// The value as the data JSON decodes to: itself when it is a text, a boolean, null, a number, an object of any values or a list of them;
// otherwise what its JSON encoding decodes to, numbers kept as written, or, when it has none, the text it reads as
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

// Text a value with no JSON form reads as: what its String or Error method says, or else the name of its type, which holds nothing of it
func unshapedText(value any) string {
	switch v := value.(type) {
	case fmt.Stringer:
		return v.String()
	case error:
		return v.Error()
	}
	return fmt.Sprintf("%T", value)
}

// A number as JSON writes it, the whole of it
var jsonNumber = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)

// The number as Python's json.dumps writes it, and whether the value is a number at all. A JSON number is read as Python's json.loads
// reads it, an integer as an int and any other as a float, so -0 is 0, 1E3 is 1000.0 and 1e400 is Infinity, and a float is written as
// Python's repr writes it, 8080.0 and 1e+16 alike; one that is no valid JSON number is no number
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

// A float of the size it has as Python's repr writes it: the fewest digits that read back as it, in an exponent form once its decimal
// point would stand more than sixteen places right of the first digit or four places left of it, a two digit exponent at the least,
// and else in a plain form that always has a fraction. Not a number and the infinities are written as Python's JSON writes them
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

// A number kept as it is, or masked: an integer too long to write as text is masked whole, and one under a key that names a credential,
// or equal to a value held for the profile, is masked when the redactor masks it as the field "key": number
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

// How many digits an integer written as text has, 0 for a number with a fraction or an exponent
func integerDigits(literal string) int {
	digits := strings.TrimPrefix(literal, "-")
	if strings.ContainsAny(digits, ".eE") {
		return 0
	}
	return len(digits)
}

// The key a list under the key weighs its numbers under: the singular of a plural key whose singular names a credential, api_keys giving
// api_key, else the key itself. A plural of token is a list of token ids, as stop_tokens and input_tokens are, and keeps its key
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

// A text masked as a quoted JSON field under its key, or alone when it has none, so a closing quote an assignment pattern takes in is
// seen, and taken out of the field again. The redactor runs up to four times, as a mask one pass leaves, such as the ends of a token, can
// be masked again by another rule; a field whose key did not survive, or whose value is no longer one JSON text, is masked whole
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

// Whether the redactor leaves the walked payload, as Python's JSON writer serializes it, as it is
func walkSettled(payload any, redact func(string) string) bool {
	serialized := pyDumps(payload)
	return redact(serialized) == serialized
}

// The payload as Python's json.dumps writes it with its text as written: items parted by a comma and a space, a key and its value by a
// colon and a space, the keys of an object in order, and anything with no JSON form as a text of what it reads as
func pyDumps(payload any) string {
	var b strings.Builder
	pyDump(&b, payload)
	return b.String()
}

// Writes a value as pyDumps writes it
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
