package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Canonical returns v in the canonical encoding that admission digests, receipts and stored payloads use: the text Python's json.dumps
// writes with sorted keys, compact separators and text past ASCII kept in UTF-8. An int comes out exact at any size and a float in its
// Python repr. A lone surrogate in a string comes out in its three-byte form, the bytes Python's surrogatepass encoding writes, and the
// result is then not valid UTF-8. A struct and any other Go value without a JSON type go through encoding/json first, and their objects
// come out sorted like every other object. NaN, an infinity, bytes, a value encoding/json refuses, an int past 4300 digits and nesting
// past 10000 levels are invalid_params refusals.
func Canonical(v any) ([]byte, error) {
	return canonicalBytes(v, true)
}

// CanonicalObject returns the canonical text for a JSON object, the form that receipts and stored payloads take. A value that encodes to
// anything other than an object, such as a list, a string or nil, is an invalid_params refusal, and refusals from Canonical pass through.
func CanonicalObject(v any) (string, error) {
	if kind := jsonx.KindOf(v); kind != jsonx.KindDict && kind != jsonx.KindOther {
		return "", fault.Refuse(fault.ReasonInvalidParams, "", "the value is not a JSON object")
	}
	data, err := Canonical(v)
	if err != nil {
		return "", err
	}
	if len(data) == 0 || data[0] != '{' {
		return "", fault.Refuse(fault.ReasonInvalidParams, "", "the value is not a JSON object")
	}
	return string(data), nil
}

// StoredObject returns the canonical text for a JSON object in valid UTF-8, the form a TEXT column takes. When the canonical text has a
// lone surrogate, it returns the same encoding with every character past ASCII written as a \u escape. A byte that is not UTF-8 counts
// as the lone surrogate U+DC00 plus the byte, the way jsonx reads it. jsonx.DecodeLoose reads either text back to the same value: a lone
// surrogate stays, and a split pair becomes its character. A digest over the value read back therefore treats a split pair and its
// character alike. Refusals are the refusals from CanonicalObject.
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

// StoredText returns text in valid UTF-8, the form a TEXT column takes, for a stored result or receipt. A surrogate pair split into two
// three-byte halves joins into its character, and every other lone surrogate and every byte that is not UTF-8 becomes U+FFFD. Valid
// text comes back unchanged. A payload that a digest covers goes through StoredObject instead, which keeps every surrogate.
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

// Fingerprint returns the admission fingerprint: the SHA-256 digest in 64 lowercase hex digits over the canonical bytes for the object
// {"payload": payload, "target": target}. Every exact-retry check compares fingerprints, and receipt keys are fingerprints. A lone
// surrogate goes into the digest in its three-byte form, so a split surrogate pair and its character are two payloads, and so are an
// absent key and a key with its default value. A caller reads payloads from JSON text with jsonx.DecodeLoose, or with encoding/json and
// UseNumber, so an int stays an int, because 1 and 1.0 are two payloads. Refusals are the refusals from Canonical.
func Fingerprint(target string, payload any) (string, error) {
	data, err := Canonical(map[string]any{"payload": payload, "target": target})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// canonicalBytes returns v in the canonical encoding, with text past ASCII in UTF-8 when unicode is set and in \u escapes otherwise
func canonicalBytes(v any, unicode bool) ([]byte, error) {
	data, err := jsonx.Dumps(v, jsonx.Style{Compact: true, Unicode: unicode, Sorted: true})
	if err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "", err.Error())
	}
	if !finiteJSON(data) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "", "a number is NaN or an infinity, and JSON has no form for either")
	}
	return data, nil
}

// finiteJSON reports whether data has no NaN or infinity literal outside its strings. Outside a string, the canonical encoding writes
// the letters N and I only in NaN, Infinity and -Infinity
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

// surrogate returns the code point from U+D800 to U+DFFF that the first three bytes in s spell in the UTF-8 form, and false when s
// starts with anything else
func surrogate(s string) (rune, bool) {
	if len(s) < 3 || s[0] != 0xed || s[1] < 0xa0 || s[1] > 0xbf || s[2] < 0x80 || s[2] > 0xbf {
		return 0, false
	}
	return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), true
}
