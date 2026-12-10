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

// replacement is U+FFFD, written by StoredText for lone surrogates and invalid UTF-8 bytes.
const replacement = string(utf8.RuneError)

// invalidParams reports whether err is an invalid_params refusal.
func invalidParams(err error) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "", ""))
}

// sha256Hex returns the lowercase hex SHA-256 digest for text.
func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// escaped formats a 4-digit hex code point as a JSON \u escape.
func escaped(code string) string {
	return `\u` + code
}

// TestCanonicalSortsCompact verifies sorted keys, compact separators, UTF-8 preservation, escapes, and number formatting in Canonical.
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
		{"non-ASCII UTF-8", map[string]any{"t": "héllo 日本 😀"}, `{"t":"héllo 日本 😀"}`},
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
		{"list order", []any{"b", "a"}, `["b","a"]`},
		{"literal-like strings", map[string]any{"x": "NaN", "Infinity": "I", "q": "a\"NaN"},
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

// TestCanonicalRefuses verifies that NaN, infinity, byte slices, unencodable values, >4300-digit ints, and >10000-deep nesting fail
// with invalid_params.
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
		{"negative infinity in list", []any{int64(1), math.Inf(-1)}},
		{"float32 nan", map[string]any{"x": float32(math.NaN())}},
		{"bytes", map[string]any{"b": []byte("x")}},
		{"channel", map[string]any{"c": make(chan int)}},
		{"NaN number text", map[string]any{"n": json.Number("NaN")}},
		{"int exceeding 4300 digits", map[string]any{"n": json.Number(strings.Repeat("9", 4301))}},
		{"nesting exceeding 10000 levels", deep},
	}
	for _, c := range cases {
		if got, err := Canonical(c.value); !invalidParams(err) {
			t.Errorf("%s: Canonical = %q, %v, want invalid_params", c.name, got, err)
		}
	}
}

// TestCanonicalObject verifies that CanonicalObject accepts only JSON objects and returns invalid_params for other values.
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
			t.Errorf("%s: CanonicalObject = %q, %v, want invalid_params", c.name, got, err)
		}
	}
}

// TestStoredObject verifies UTF-8 normalization, surrogate escaping, and fingerprint round-tripping in StoredObject.
func TestStoredObject(t *testing.T) {
	high, low := escaped("d83d"), escaped("de00")
	cases := []struct {
		name  string
		value map[string]any
		want  string
	}{
		{"valid UTF-8 stays canonical", map[string]any{"t": "é 😀"}, `{"t":"é 😀"}`},
		{"lone surrogate", map[string]any{"a": "\xed\xa0\xbd", "b": "é"}, `{"a":"` + high + `","b":"` + escaped("00e9") + `"}`},
		{"split pair", map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}, `{"t":"` + high + low + `"}`},
		{"invalid UTF-8 byte", map[string]any{"a": "x\xffy"}, `{"a":"x` + escaped("dcff") + `y"}`},
		{"astral character beside surrogate", map[string]any{"a": "\xed\xa0\xbd", "b": "😀"},
			`{"a":"` + high + `","b":"` + high + low + `"}`},
	}
	for _, c := range cases {
		got, err := StoredObject(c.value)
		if err != nil || got != c.want {
			t.Errorf("%s: StoredObject = %q, %v, want %q", c.name, got, err, c.want)
			continue
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: StoredObject output is not valid UTF-8: %q", c.name, got)
		}
	}

	// Lone surrogates and invalid UTF-8 bytes preserve the same fingerprint after decoding.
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
			t.Errorf("fingerprint mismatch after round-trip for %q: before=%s after=%s", value, before, after)
		}
	}

	// Split surrogate pairs decode as their joined character and match its fingerprint.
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
		t.Errorf("decoded split pair fingerprint = %s, want %s", joined, character)
	}

	if got, err := StoredObject([]any{"x"}); !invalidParams(err) {
		t.Errorf("StoredObject(list) = %q, %v, want invalid_params", got, err)
	}
}

// TestStoredText verifies surrogate pair joining and U+FFFD replacement in StoredText.
func TestStoredText(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"valid", "héllo 😀 " + replacement, "héllo 😀 " + replacement},
		{"split pair", "a\xed\xa0\xbd\xed\xb8\x80b", "a😀b"},
		{"lone high", "a\xed\xa0\xbdb", "a" + replacement + "b"},
		{"lone low", "\xed\xb8\x80", replacement},
		{"reversed pair", "\xed\xb8\x80\xed\xa0\xbd", replacement + replacement},
		{"two highs and low", "\xed\xa0\xbd\xed\xa0\xbd\xed\xb8\x80", replacement + "😀"},
		{"invalid UTF-8 byte", "x\xffy", "x" + replacement + "y"},
		{"truncated surrogate", "\xed\xa0", replacement + replacement},
		{"replacement beside bad byte", replacement + "\xff", replacement + replacement},
	}
	for _, c := range cases {
		got := StoredText(c.text)
		if got != c.want {
			t.Errorf("%s: StoredText(%q) = %q, want %q", c.name, c.text, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: StoredText(%q) is not valid UTF-8", c.name, c.text)
		}
	}
}

// TestFingerprintVectors verifies Fingerprint output against expected canonical SHA-256 digests.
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
		{"non-ASCII text", "t", "héllo 😀", `{"payload":"héllo 😀","target":"t"}`},
		{"split surrogate pair", "t", "\xed\xa0\xbd\xed\xb8\x80", `{"payload":"` + "\xed\xa0\xbd\xed\xb8\x80" + `","target":"t"}`},
		{"null payload", "t", nil, `{"payload":null,"target":"t"}`},
	}
	for _, c := range cases {
		got, err := Fingerprint(c.target, c.payload)
		if err != nil {
			t.Fatalf("%s: Fingerprint returned %v", c.name, err)
		}
		if want := sha256Hex(c.text); got != want {
			t.Errorf("%s: Fingerprint = %s, want %s (digest of %s)", c.name, got, want, c.text)
		}
		if len(got) != 64 || strings.Trim(got, "0123456789abcdef") != "" {
			t.Errorf("%s: Fingerprint = %q, want 64 lowercase hex digits", c.name, got)
		}
	}
}

// TestFingerprintIdentity verifies key-order/int-type invariance and sensitivity to targets, floats, defaults, and surrogates.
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
			t.Errorf("%s: payloads produced distinct fingerprints", c.name)
		}
	}
	differ := []struct {
		name string
		a, b any
	}{
		{"surrogate pair vs character", "\U0001f600", "\xed\xa0\xbd\xed\xb8\x80"},
		{"absent key vs default", map[string]any{"input_tokens": 1}, map[string]any{"input_tokens": 1, "output_tokens": 0}},
		{"int vs float", map[string]any{"n": int64(1)}, map[string]any{"n": 1.0}},
		{"intent", map[string]any{"input": "x", "intent": "queue"}, map[string]any{"input": "x", "intent": "steer"}},
		{"payload", map[string]any{"text": "same words"}, map[string]any{"text": "tampered"}},
	}
	for _, c := range differ {
		if digest("t", c.a) == digest("t", c.b) {
			t.Errorf("%s: distinct payloads produced identical fingerprints", c.name)
		}
	}
	if digest("s-1", "x") == digest("s-2", "x") {
		t.Error("distinct targets produced identical fingerprints")
	}
	for _, payload := range []any{math.NaN(), []byte("x"), map[string]any{"x": math.Inf(1)}} {
		if got, err := Fingerprint("t", payload); !invalidParams(err) {
			t.Errorf("Fingerprint(%v) = %q, %v, want invalid_params", payload, got, err)
		}
	}
}
