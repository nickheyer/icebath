package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Canonical encodes v as compact sorted JSON with raw UTF-8 characters (matching Python json.dumps).
// Lone surrogates use 3-byte surrogatepass encoding; non-JSON Go types marshal via encoding/json first. Rejects NaN, infinity, byte
// slices, >4300-digit ints, and >10000-level nesting with invalid_params.
func Canonical(v any) ([]byte, error) {
	return canonicalBytes(v, true)
}

// CanonicalObject encodes a JSON object as canonical text, rejecting non-object values with invalid_params.
func CanonicalObject(v any) (string, error) {
	if kind := jsonx.KindOf(v); kind != jsonx.KindDict && kind != jsonx.KindOther {
		return "", fault.Refuse(fault.ReasonInvalidParams, "", "value is not a JSON object")
	}
	data, err := Canonical(v)
	if err != nil {
		return "", err
	}
	if len(data) == 0 || data[0] != '{' {
		return "", fault.Refuse(fault.ReasonInvalidParams, "", "value is not a JSON object")
	}
	return string(data), nil
}

// StoredObject returns CanonicalObject output as valid UTF-8 for TEXT columns, \u-escaping non-ASCII code points when lone surrogates
// are present so jsonx.DecodeLoose decodes both forms identically.
func StoredObject(v any) (string, error) {
	text, err := CanonicalObject(v)
	if err != nil || utf8.ValidString(text) {
		return text, err
	}
	data, err := canonicalBytes(v, false)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// StoredText normalizes text to valid UTF-8 for stored results and receipts by joining split surrogate pairs and replacing lone
// surrogates or invalid bytes with U+FFFD.
func StoredText(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	b := make([]byte, 0, len(text))
	for i := 0; i < len(text); {
		if r, n := utf8.DecodeRuneInString(text[i:]); r != utf8.RuneError || n != 1 {
			b = utf8.AppendRune(b, r)
			i += n
			continue
		}
		high, ok := surrogate(text[i:])
		if !ok {
			b = utf8.AppendRune(b, utf8.RuneError)
			i++
			continue
		}
		if low, paired := surrogate(text[i+3:]); paired && high <= 0xdbff && low >= 0xdc00 {
			b = utf8.AppendRune(b, 0x10000+(high-0xd800)<<10+(low-0xdc00))
			i += 6
			continue
		}
		b = utf8.AppendRune(b, utf8.RuneError)
		i += 3
	}
	return string(b)
}

// Fingerprint returns the lowercase hex SHA-256 digest of Canonical({"payload": payload, "target": target}).
// Callers decode stored JSON with jsonx.DecodeLoose or encoding/json.UseNumber to preserve integer vs float distinctions.
func Fingerprint(target string, payload any) (string, error) {
	data, err := Canonical(map[string]any{"payload": payload, "target": target})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// canonicalBytes encodes v as canonical JSON, using raw UTF-8 when unicode is true or \u escapes otherwise.
func canonicalBytes(v any, unicode bool) ([]byte, error) {
	data, err := jsonx.Dumps(v, jsonx.Style{Compact: true, Unicode: unicode, Sorted: true})
	if err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "", err.Error())
	}
	if !finiteJSON(data) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "", "JSON cannot encode NaN or infinity")
	}
	return data, nil
}

// finiteJSON reports whether data contains no unquoted NaN or Infinity literals.
func finiteJSON(data []byte) bool {
	quoted := false
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == 'N' || c == 'I'):
			return false
		}
	}
	return true
}

// surrogate decodes a 3-byte UTF-8-encoded surrogate (U+D800..U+DFFF) at the start of s.
func surrogate(s string) (rune, bool) {
	if len(s) < 3 || s[0] != 0xed || s[1] < 0xa0 || s[1] > 0xbf || s[2] < 0x80 || s[2] > 0xbf {
		return 0, false
	}
	return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), true
}
