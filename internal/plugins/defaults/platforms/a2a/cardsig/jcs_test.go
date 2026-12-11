package cardsig

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestCanonicalReferenceTestdata runs the test data of the RFC 8785 reference implementation (cyberphone/json-canonicalization): each
// input must canonicalize to its output byte for byte, and each output must be a fixed point.
func TestCanonicalReferenceTestdata(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"arrays", "french", "structures", "unicode", "values", "weird"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := vectorFile(t, "json-canonicalization", "input", name+".json")
			want := vectorFile(t, "json-canonicalization", "output", name+".json")
			got, err := Canonical(input)
			if err != nil {
				t.Fatalf("json-canonicalization testdata/input/%s.json: refused (%v), want %q", name, err, want)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("json-canonicalization testdata/input/%s.json:\n got %q\nwant %q", name, got, want)
			}
			again, err := Canonical(want)
			if err != nil || !bytes.Equal(again, want) {
				t.Errorf("json-canonicalization testdata/output/%s.json: canonicalizing the canonical form gave %q (%v), want it unchanged",
					name, again, err)
			}
		})
	}
}

// TestCanonicalRFC8785Sample canonicalizes the sample of RFC 8785 section 3.2.2 and compares it with the octets section 3.2.4 lists.
func TestCanonicalRFC8785Sample(t *testing.T) {
	t.Parallel()
	input := vectorFile(t, "rfc8785", "section-3.2.2-input.json")
	want, err := hex.DecodeString(strings.Join(strings.Fields(string(vectorFile(t, "rfc8785", "section-3.2.4-output.hex"))), ""))
	if err != nil {
		t.Fatalf("RFC 8785 section 3.2.4: the listed octets do not decode: %v", err)
	}
	got, err := Canonical(input)
	if err != nil {
		t.Fatalf("RFC 8785 section 3.2.2 sample: refused (%v), want %q", err, want)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("RFC 8785 sections 3.2.2 to 3.2.4 sample:\n got %q\nwant %q", got, want)
	}
}

// TestCanonicalRFC8785Sorting canonicalizes the property sorting sample of RFC 8785 section 3.2.3, whose names only sort as the RFC
// lists when compared as UTF-16 code units (the emoji sorts before U+FB33, the reverse of their UTF-8 and code point order).
func TestCanonicalRFC8785Sorting(t *testing.T) {
	t.Parallel()
	var want []string
	vectorJSON(t, &want, "rfc8785", "section-3.2.3-order.json")
	got, err := Canonical(vectorFile(t, "rfc8785", "section-3.2.3-input.json"))
	if err != nil {
		t.Fatalf("RFC 8785 section 3.2.3 sample: refused (%v), want the values in the order %q", err, want)
	}
	decoder := json.NewDecoder(bytes.NewReader(got))
	var order []string
	for i := 0; ; i++ {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("RFC 8785 section 3.2.3 sample: the canonical form %q is not JSON: %v", got, err)
		}
		// Tokens alternate name, value after the opening brace, so values sit at the even positions from 2.
		if text, ok := token.(string); ok && i%2 == 0 {
			order = append(order, text)
		}
	}
	if !slices.Equal(order, want) {
		t.Errorf("RFC 8785 section 3.2.3 sample: values came out in the order %q, want %q (canonical form %q)", order, want, got)
	}
}

// numberSample is one row of the RFC 8785 Appendix B table: the IEEE 754 bits in hexadecimal and the required serialization.
type numberSample struct {
	IEEE    string `json:"ieee"`
	JSON    string `json:"json"`
	Comment string `json:"comment"`
}

// TestCanonicalRFC8785Numbers checks every row of the RFC 8785 Appendix B table through JSON input, the only way a number reaches the
// package. Each double is written three ways (25 significant digits, the shortest round-trip form, and the RFC's own serialization) and
// every form must canonicalize to the table's serialization. The NaN and Infinity rows have no JSON form; their reachable counterparts,
// literals that overflow a double and the non-JSON tokens, must be refused (RFC 8785 section 3.2.2.3).
func TestCanonicalRFC8785Numbers(t *testing.T) {
	t.Parallel()
	var rows []numberSample
	vectorJSON(t, &rows, "rfc8785", "appendix-b.json")
	if len(rows) != 26 {
		t.Fatalf("RFC 8785 Appendix B: loaded %d rows, want 26", len(rows))
	}
	nonFinite := 0
	for _, row := range rows {
		name := fmt.Sprintf("RFC 8785 Appendix B row %s (%q)", row.IEEE, row.Comment)
		bits, err := strconv.ParseUint(row.IEEE, 16, 64)
		if err != nil {
			t.Fatalf("%s: the IEEE 754 column does not parse: %v", name, err)
		}
		value := math.Float64frombits(bits)
		if row.JSON == "" {
			if !math.IsNaN(value) && !math.IsInf(value, 0) {
				t.Fatalf("%s: the row has no serialization but %v is finite", name, value)
			}
			nonFinite++
			continue
		}
		long, short := strconv.FormatFloat(value, 'e', 24, 64), strconv.FormatFloat(value, 'g', -1, 64)
		for _, literal := range []string{long, short} {
			if parsed, err := strconv.ParseFloat(literal, 64); err != nil || math.Float64bits(parsed) != bits {
				t.Fatalf("%s: the input literal %s does not denote the row's double", name, literal)
			}
		}
		if parsed, err := strconv.ParseFloat(row.JSON, 64); err != nil || parsed != value {
			t.Fatalf("%s: the RFC's serialization %s does not denote the row's value %v", name, row.JSON, value)
		}
		for _, literal := range []string{long, short, row.JSON} {
			got, err := Canonical([]byte("[" + literal + "]"))
			if err != nil {
				t.Errorf("%s: the literal %s was refused (%v), want %s", name, literal, err, row.JSON)
				continue
			}
			if want := "[" + row.JSON + "]"; string(got) != want {
				t.Errorf("%s: the literal %s canonicalized to %s, want %s", name, literal, got, want)
			}
		}
	}
	if nonFinite != 2 {
		t.Errorf("RFC 8785 Appendix B: %d NaN or Infinity rows, want 2", nonFinite)
	}
	for _, literal := range []string{"1e400", "-1e400", "1.7976931348623159e308", "NaN", "Infinity", "-Infinity"} {
		if got, err := Canonical([]byte("[" + literal + "]")); err == nil {
			t.Errorf("RFC 8785 section 3.2.2.3, the number %s: canonicalized to %s, want it refused as not a finite double", literal, got)
		}
	}
}

// TestCanonicalRFC8785Strings checks the string rules of RFC 8785 section 3.2.2.2: U+0008, U+0009, U+000A, U+000C and U+000D become \b,
// \t, \n, \f and \r; every other code point below U+0020 becomes a lowercase \u00hh escape; quote and backslash become \" and \\; every
// other code point, U+007F, U+2028, U+2029 and characters beyond the BMP included, is written as itself in UTF-8.
func TestCanonicalRFC8785Strings(t *testing.T) {
	t.Parallel()
	short := map[int]string{0x08: `\b`, 0x09: `\t`, 0x0a: `\n`, 0x0c: `\f`, 0x0d: `\r`}
	type sample struct{ input, want string }
	var samples []sample
	for code := range 0x20 {
		want, ok := short[code]
		if !ok {
			want = fmt.Sprintf(`\u%04x`, code)
		}
		samples = append(samples, sample{fmt.Sprintf(`"\u%04X"`, code), `"` + want + `"`})
	}
	samples = append(samples,
		sample{`"\""`, `"\""`},
		sample{`"\\"`, `"\\"`},
		sample{`"\/"`, `"/"`},
		sample{`"Ab"`, `"Ab"`},
		sample{`"\u007f"`, "\"\x7f\""},
		sample{`"\u0080ö"`, "\"\u0080ö\""},
		sample{`"  "`, "\"  \""},
		sample{`"￿"`, "\"￿\""},
		sample{`"😀"`, "\"\U0001F600\""},
		sample{"\"é\U0001F600\"", "\"é\U0001F600\""},
		// An escaped backslash followed by the letters of an escape is text, not a surrogate escape.
		sample{`"\\ud800"`, `"\\ud800"`},
		sample{`"\\😀"`, "\"\\\\\U0001F600\""},
		sample{`{"\n":"\u000A"}`, `{"\n":"\n"}`},
	)
	for _, each := range samples {
		got, err := Canonical([]byte(each.input))
		if err != nil {
			t.Errorf("RFC 8785 section 3.2.2.2, input %s: refused (%v), want %q", each.input, err, each.want)
			continue
		}
		if string(got) != each.want {
			t.Errorf("RFC 8785 section 3.2.2.2, input %s: got %q, want %q", each.input, got, each.want)
		}
	}
}

// TestCanonicalRefusals checks the inputs RFC 8785 requires an implementation to refuse, because no signer could have produced one
// canonical form for them: lone surrogates (section 3.2.2.2, whose example is U+DEAD), duplicate property names and text that is not
// UTF-8 (section 3.1 requires I-JSON, RFC 7493 sections 2.1 and 2.3), non-finite numbers, and anything that is not one JSON value. Nesting
// deeper than the package's bound is refused too.
func TestCanonicalRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct{ what, input string }{
		{"the lone low surrogate U+DEAD", `"\uDEAD"`},
		{"a lone high surrogate", `"\uD800"`},
		{"a high surrogate followed by a letter", `"\uD800A"`},
		{"a high surrogate followed by an escaped backslash", `"\uD800\\u0041"`},
		{"a low surrogate before a high one", `"\uDC00\uD800"`},
		{"a lone surrogate in a property name", `{"\ud800":1}`},
		{"a duplicate property name", `{"a":1,"a":2}`},
		{"a duplicate property name written with an escape", `{"a":1,"a":2}`},
		{"a duplicate property name in a nested object", `{"x":[{"b":1,"b":2}]}`},
		{"an invalid UTF-8 octet", "\"\xff\""},
		{"a truncated UTF-8 sequence", "\"\xc3\x28\""},
		{"an overlong UTF-8 encoding", "\"\xc0\xaf\""},
		{"an encoded surrogate", "\"\xed\xa0\x80\""},
		{"a second JSON value", `{} {}`},
		{"a stray closing bracket", `[1]]`},
		{"a trailing comma", `[1,]`},
		{"a missing colon", `{"a" 1}`},
		{"an unquoted name", `{a:1}`},
		{"a raw control character in a string", "\"a\x01b\""},
		{"no value", ``},
		{"nesting deeper than the bound", strings.Repeat("[", maxDepth+2) + strings.Repeat("]", maxDepth+2)},
	}
	for _, each := range cases {
		if got, err := Canonical([]byte(each.input)); err == nil {
			t.Errorf("input with %s (%q): canonicalized to %q, want it refused", each.what, each.input, got)
		}
	}
	deepest := strings.Repeat("[", maxDepth+1) + strings.Repeat("]", maxDepth+1)
	if got, err := Canonical([]byte(deepest)); err != nil || string(got) != deepest {
		t.Errorf("nesting exactly at the bound: got %q (%v), want it unchanged", got, err)
	}
}

// TestCanonicalDropsSignatures checks the A2A detached payload: only the top-level "signatures" member is left out, and members of that
// name deeper in the card are signed like any other.
func TestCanonicalDropsSignatures(t *testing.T) {
	t.Parallel()
	input := `{"signatures":[{"protected":"x","signature":"y"}], "b":{"signatures":1}, "a":[{"signatures":2}]}`
	want := `{"a":[{"signatures":2}],"b":{"signatures":1}}`
	got, err := Canonical([]byte(input))
	if err != nil || string(got) != want {
		t.Errorf("card %s: got %q (%v), want %q", input, got, err, want)
	}
	// A top-level array has no members to drop.
	if got, err := Canonical([]byte(`[{"signatures":1}]`)); err != nil || string(got) != `[{"signatures":1}]` {
		t.Errorf(`array [{"signatures":1}]: got %q (%v), want it unchanged`, got, err)
	}
}
