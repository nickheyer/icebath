package authority

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// replacement is U+FFFD, the character StoredText writes for each lone surrogate and each byte that is not UTF-8.
const replacement = string(utf8.RuneError)

// invalidParams reports whether err is an invalid_params refusal.
func invalidParams(err error) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "", ""))
}

// sha256Hex returns the SHA-256 digest for text in lowercase hex.
func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// escaped returns the JSON escape for the code point with the four hex digits in code.
func escaped(code string) string {
	return `\u` + code
}

// TestCanonicalSortsCompact checks the canonical encoding byte for byte: sorted keys in code point order, compact separators, text past
// ASCII in UTF-8, the escapes Python writes and Python reprs for numbers.
func TestCanonicalSortsCompact(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{"nested", map[string]any{"b": int64(1), "a": []any{int64(1), 2.5, "x"}, "c": map[string]any{"z": nil, "y": true}},
			`{"a":[1,2.5,"x"],"b":1,"c":{"y":true,"z":null}}`},
		{"ordered object", jsonx.NewObject("b", 1, "a", 2), `{"a":2,"b":1}`},
		{"code point order", map[string]any{"é": 1, "z": 1, "Z": 1, "a": 1, "😀": 1, "日": 1}, `{"Z":1,"a":1,"z":1,"é":1,"日":1,"😀":1}`},
		{"text past ASCII", map[string]any{"t": "héllo 日本 😀"}, `{"t":"héllo 日本 😀"}`},
		{"escapes", map[string]any{"t": "a\"b\\c\n\t\b\f\r\x01\x7f<>&\xe2\x80\xa8"},
			`{"t":"a\"b\\c\n\t\b\f\r` + escaped("0001") + "\x7f<>&\xe2\x80\xa8\"}"},
		{"numbers", map[string]any{"i": int64(-7), "f": 1.0, "e": 1e16, "small": 0.0001, "tiny": 1e-05, "n": json.Number("10"),
			"nf": json.Number("1.50"), "big": json.Number("123456789012345678901234567890"), "u": uint64(math.MaxUint64), "yes": true},
			`{"big":123456789012345678901234567890,"e":1e+16,"f":1.0,"i":-7,"n":10,"nf":1.5,"small":0.0001,"tiny":1e-05,` +
				`"u":18446744073709551615,"yes":true}`},
		{"struct", struct {
			B int    `json:"b"`
			A string `json:"a"`
		}{B: 1, A: "x"}, `{"a":"x","b":1}`},
		{"raw object", json.RawMessage(`{"b": [2, 1], "a": {"d": 1, "c": 2}}`), `{"a":{"c":2,"d":1},"b":[2,1]}`},
		{"empty containers", map[string]any{"l": []any{}, "o": map[string]any{}}, `{"l":[],"o":{}}`},
		{"list keeps order", []any{"b", "a"}, `["b","a"]`},
		{"words that look like literals", map[string]any{"x": "NaN", "Infinity": "I", "q": "a\"NaN"},
			`{"Infinity":"I","q":"a\"NaN","x":"NaN"}`},
	}
	for _, c := range cases {
		got, err := Canonical(c.value)
		if err != nil {
			t.Fatalf("%s: Canonical returned %v", c.name, err)
		}
		if string(got) != c.want {
			t.Errorf("%s: Canonical = %s, want %s", c.name, got, c.want)
		}
	}
}

// TestCanonicalRefuses checks that values JSON cannot carry are invalid_params refusals: NaN and the infinities, bytes, values
// encoding/json refuses, ints past 4300 digits and nesting past 10000 levels.
func TestCanonicalRefuses(t *testing.T) {
	deep := any(nil)
	for range 10002 {
		deep = []any{deep}
	}
	cases := []struct {
		name  string
		value any
	}{
		{"nan", map[string]any{"x": math.NaN()}},
		{"infinity", map[string]any{"x": math.Inf(1)}},
		{"negative infinity in a list", []any{int64(1), math.Inf(-1)}},
		{"float32 nan", map[string]any{"x": float32(math.NaN())}},
		{"bytes", map[string]any{"b": []byte("x")}},
		{"channel", map[string]any{"c": make(chan int)}},
		{"NaN as number text", map[string]any{"n": json.Number("NaN")}},
		{"int past 4300 digits", map[string]any{"n": json.Number(strings.Repeat("9", 4301))}},
		{"nesting past 10000 levels", deep},
	}
	for _, c := range cases {
		if got, err := Canonical(c.value); !invalidParams(err) {
			t.Errorf("%s: Canonical = %q, %v, want an invalid_params refusal", c.name, got, err)
		}
	}
}

// TestCanonicalObject checks that only a value encoding to a JSON object passes, and that the text equals the Canonical bytes.
func TestCanonicalObject(t *testing.T) {
	passes := []struct {
		name  string
		value any
		want  string
	}{
		{"map", map[string]any{"b": 1, "a": "x"}, `{"a":"x","b":1}`},
		{"ordered object", jsonx.NewObject("b", 1, "a", "x"), `{"a":"x","b":1}`},
		{"nil map", map[string]any(nil), `{}`},
		{"string map", map[string]string{"b": "2", "a": "1"}, `{"a":"1","b":"2"}`},
		{"struct", struct {
			Z bool `json:"z"`
			A int  `json:"a"`
		}{Z: true, A: 3}, `{"a":3,"z":true}`},
		{"raw object", json.RawMessage(`{"b":1,"a":2}`), `{"a":2,"b":1}`},
	}
	for _, c := range passes {
		got, err := CanonicalObject(c.value)
		if err != nil || got != c.want {
			t.Errorf("%s: CanonicalObject = %q, %v, want %q", c.name, got, err, c.want)
		}
	}
	refused := []struct {
		name  string
		value any
	}{
		{"list", []any{int64(1)}},
		{"string", "text"},
		{"nil", nil},
		{"nil ordered object", (*jsonx.Object)(nil)},
		{"int", int64(1)},
		{"bool", true},
		{"raw list", json.RawMessage(`[1]`)},
		{"object with nan", map[string]any{"x": math.NaN()}},
	}
	for _, c := range refused {
		if got, err := CanonicalObject(c.value); !invalidParams(err) {
			t.Errorf("%s: CanonicalObject = %q, %v, want an invalid_params refusal", c.name, got, err)
		}
	}
}

// TestStoredObject checks that the stored text is valid UTF-8, equals the canonical text when that is valid, escapes every character
// past ASCII when the canonical text has a lone surrogate, and reads back to a value with the digest the surrogate rules give.
func TestStoredObject(t *testing.T) {
	high, low := escaped("d83d"), escaped("de00")
	cases := []struct {
		name  string
		value map[string]any
		want  string
	}{
		{"valid text stays canonical", map[string]any{"t": "é 😀"}, `{"t":"é 😀"}`},
		{"lone surrogate", map[string]any{"a": "\xed\xa0\xbd", "b": "é"}, `{"a":"` + high + `","b":"` + escaped("00e9") + `"}`},
		{"split pair", map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}, `{"t":"` + high + low + `"}`},
		{"byte that is not UTF-8", map[string]any{"a": "x\xffy"}, `{"a":"x` + escaped("dcff") + `y"}`},
		{"astral character beside a surrogate", map[string]any{"a": "\xed\xa0\xbd", "b": "😀"},
			`{"a":"` + high + `","b":"` + high + low + `"}`},
	}
	for _, c := range cases {
		got, err := StoredObject(c.value)
		if err != nil || got != c.want {
			t.Errorf("%s: StoredObject = %q, %v, want %q", c.name, got, err, c.want)
			continue
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: StoredObject returned text that is not UTF-8: %q", c.name, got)
		}
	}

	// A lone surrogate and a byte that is not UTF-8 read back to the same digest
	for _, value := range []map[string]any{{"a": "\xed\xa0\xbd", "b": "é"}, {"a": "x\xffy"}} {
		stored, err := StoredObject(value)
		if err != nil {
			t.Fatalf("StoredObject(%q) returned %v", value, err)
		}
		read, err := jsonx.DecodeLoose([]byte(stored))
		if err != nil {
			t.Fatalf("DecodeLoose(%q) returned %v", stored, err)
		}
		before, _ := Fingerprint("s", value)
		after, _ := Fingerprint("s", read)
		if before != after {
			t.Errorf("the digest for %q moved after a store and a read: %s, then %s", value, before, after)
		}
	}

	// A split pair reads back as its character, so the digest over the stored value equals the digest for the character
	stored, err := StoredObject(map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"})
	if err != nil {
		t.Fatalf("StoredObject returned %v", err)
	}
	read, err := jsonx.DecodeLoose([]byte(stored))
	if err != nil {
		t.Fatalf("DecodeLoose(%q) returned %v", stored, err)
	}
	joined, _ := Fingerprint("s", read)
	character, _ := Fingerprint("s", map[string]any{"t": "😀"})
	if joined != character {
		t.Errorf("a stored split pair read back with digest %s, want the character digest %s", joined, character)
	}

	if got, err := StoredObject([]any{"x"}); !invalidParams(err) {
		t.Errorf("StoredObject(list) = %q, %v, want an invalid_params refusal", got, err)
	}
}

// TestStoredText checks that a split surrogate pair joins into its character, that every other lone surrogate and every byte that is
// not UTF-8 becomes U+FFFD, and that valid text comes back unchanged.
func TestStoredText(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"valid", "héllo 😀 " + replacement, "héllo 😀 " + replacement},
		{"split pair", "a\xed\xa0\xbd\xed\xb8\x80b", "a😀b"},
		{"lone high", "a\xed\xa0\xbdb", "a" + replacement + "b"},
		{"lone low", "\xed\xb8\x80", replacement},
		{"reversed pair", "\xed\xb8\x80\xed\xa0\xbd", replacement + replacement},
		{"two highs and a low", "\xed\xa0\xbd\xed\xa0\xbd\xed\xb8\x80", replacement + "😀"},
		{"byte that is not UTF-8", "x\xffy", "x" + replacement + "y"},
		{"cut surrogate", "\xed\xa0", replacement + replacement},
		{"replacement character beside a bad byte", replacement + "\xff", replacement + replacement},
	}
	for _, c := range cases {
		got := StoredText(c.text)
		if got != c.want {
			t.Errorf("%s: StoredText(%q) = %q, want %q", c.name, c.text, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: StoredText(%q) is not UTF-8", c.name, c.text)
		}
	}
}

// TestFingerprintVectors checks each fingerprint against the SHA-256 digest of its exact canonical text, for the payload shapes the
// upstream authority and worker contract tests digest.
func TestFingerprintVectors(t *testing.T) {
	cases := []struct {
		name    string
		target  string
		payload any
		text    string
	}{
		{"mutation receipt key", "s-key", map[string]any{"principal": "principal-a", "request": "req-key"},
			`{"payload":{"principal":"principal-a","request":"req-key"},"target":"s-key"}`},
		{"mutation digest", "s-key", map[string]any{"operation": "sidebar", "payload": map[string]any{"pinned": true},
			"expected_revision": int64(0)},
			`{"payload":{"expected_revision":0,"operation":"sidebar","payload":{"pinned":true}},"target":"s-key"}`},
		{"chat pick digest", "s-pick", map[string]any{"operation": "model", "payload": map[string]any{"model": "model-a"},
			"expected_revision": int64(0), "expected_generation": int64(0)},
			`{"payload":{"expected_generation":0,"expected_revision":0,"operation":"model","payload":{"model":"model-a"}},` +
				`"target":"s-pick"}`},
		{"admission digest", "sess-1", map[string]any{"input": map[string]any{"text": "hello"}, "intent": "queue"},
			`{"payload":{"input":{"text":"hello"},"intent":"queue"},"target":"sess-1"}`},
		{"worker claim", "s1", map[string]any{"execution_id": "e1", "kind": "child", "principal": "subject-a"},
			`{"payload":{"execution_id":"e1","kind":"child","principal":"subject-a"},"target":"s1"}`},
		{"worker receipt", "s", map[string]any{"operation": "message.append", "payload": map[string]any{"role": "assistant",
			"content": "hello"}},
			`{"payload":{"operation":"message.append","payload":{"content":"hello","role":"assistant"}},"target":"s"}`},
		{"text past ASCII", "t", "héllo 😀", `{"payload":"héllo 😀","target":"t"}`},
		{"split surrogate pair", "t", "\xed\xa0\xbd\xed\xb8\x80", `{"payload":"` + "\xed\xa0\xbd\xed\xb8\x80" + `","target":"t"}`},
		{"null payload", "t", nil, `{"payload":null,"target":"t"}`},
	}
	for _, c := range cases {
		got, err := Fingerprint(c.target, c.payload)
		if err != nil {
			t.Fatalf("%s: Fingerprint returned %v", c.name, err)
		}
		if want := sha256Hex(c.text); got != want {
			t.Errorf("%s: Fingerprint = %s, want %s, the digest of %s", c.name, got, want, c.text)
		}
		if len(got) != 64 || strings.Trim(got, "0123456789abcdef") != "" {
			t.Errorf("%s: Fingerprint = %q, want 64 lowercase hex digits", c.name, got)
		}
	}
}

// TestFingerprintIdentity checks which payloads share a fingerprint: key order and the Go type of a JSON int do not matter, while a
// surrogate pair against its character, an absent key against a key with its default, an int against a float, another intent and
// another target all do.
func TestFingerprintIdentity(t *testing.T) {
	digest := func(target string, payload any) string {
		t.Helper()
		got, err := Fingerprint(target, payload)
		if err != nil {
			t.Fatalf("Fingerprint(%q, %v) returned %v", target, payload, err)
		}
		return got
	}
	same := []struct {
		name string
		a, b any
	}{
		{"key order", jsonx.NewObject("b", 1, "a", 2), map[string]any{"a": 2, "b": 1}},
		{"int types", map[string]any{"n": json.Number("1")}, map[string]any{"n": int64(1)}},
		{"int and uint", []any{int(7)}, []any{uint8(7)}},
	}
	for _, c := range same {
		if digest("t", c.a) != digest("t", c.b) {
			t.Errorf("%s: the two payloads have different fingerprints, want one", c.name)
		}
	}
	differ := []struct {
		name string
		a, b any
	}{
		{"surrogate pair and its character", "\U0001f600", "\xed\xa0\xbd\xed\xb8\x80"},
		{"absent key and a default", map[string]any{"input_tokens": 1}, map[string]any{"input_tokens": 1, "output_tokens": 0}},
		{"int and float", map[string]any{"n": int64(1)}, map[string]any{"n": 1.0}},
		{"intent", map[string]any{"input": "x", "intent": "queue"}, map[string]any{"input": "x", "intent": "steer"}},
		{"payload", map[string]any{"text": "same words"}, map[string]any{"text": "tampered"}},
	}
	for _, c := range differ {
		if digest("t", c.a) == digest("t", c.b) {
			t.Errorf("%s: the two payloads share a fingerprint, want two", c.name)
		}
	}
	if digest("s-1", "x") == digest("s-2", "x") {
		t.Error("two targets share a fingerprint for one payload, want two")
	}
	for _, payload := range []any{math.NaN(), []byte("x"), map[string]any{"x": math.Inf(1)}} {
		if got, err := Fingerprint("t", payload); !invalidParams(err) {
			t.Errorf("Fingerprint(%v) = %q, %v, want an invalid_params refusal", payload, got, err)
		}
	}
}
