package jsonx

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
	"testing"
)

// same reports whether two floats are the same value, with NaN matching NaN and the sign of zero counted.
func same(a, b float64) bool {
	return math.IsNaN(a) && math.IsNaN(b) || a == b && math.Signbit(a) == math.Signbit(b)
}

// TestDecodeLooseNonFiniteNumbers checks that NaN, Infinity and -Infinity read as their floats and that a float literal past the
// float range reads as an infinity with its sign, inside lists and objects too, while the spellings json.loads refuses stay refused.
func TestDecodeLooseNonFiniteNumbers(t *testing.T) {
	for _, c := range []struct {
		text string
		want float64
	}{{"NaN", math.NaN()}, {"Infinity", math.Inf(1)}, {"-Infinity", math.Inf(-1)}, {"1e309", math.Inf(1)}, {"-1e400", math.Inf(-1)},
		{"1E999", math.Inf(1)}, {"1e-400", 0}, {"-0.0", math.Copysign(0, -1)}, {" 2.5\n", 2.5}} {
		got, err := DecodeLoose([]byte(c.text))
		if f, ok := got.(float64); err != nil || !ok || !same(f, c.want) {
			t.Errorf("%q decodes to %v (%v), want %v", c.text, got, err, c.want)
		}
	}
	got, err := DecodeLoose([]byte(`{"a": 1e309, "b": [NaN, -Infinity]}`))
	o, _ := got.(*Object)
	a, _ := o.Value("a").(float64)
	list, _ := o.Value("b").([]any)
	if err != nil || !math.IsInf(a, 1) || len(list) != 2 {
		t.Fatalf("nested numbers decode to %v (%v), want an infinity and a list of two", got, err)
	}
	if first, _ := list[0].(float64); !math.IsNaN(first) {
		t.Errorf("the first list item decodes to %v, want NaN", list[0])
	}
	if second, _ := list[1].(float64); !math.IsInf(second, -1) {
		t.Errorf("the second list item decodes to %v, want -Inf", list[1])
	}
	got, err = DecodeLoose([]byte("[1e999]"))
	if one, _ := got.([]any); err != nil || len(one) != 1 || one[0] != any(math.Inf(1)) {
		t.Errorf("[1e999] decodes to %v (%v), want a list with +Inf", got, err)
	}
	for _, text := range []string{"nan", "inf", "-NaN", "+Infinity", "NaN1", "Infinityx", "-Inf"} {
		var refused *DecodeError
		if _, err := DecodeLoose([]byte(text)); !errors.As(err, &refused) || !errors.Is(err, ErrValue) {
			t.Errorf("%q decodes with %v, want a DecodeError", text, err)
		}
	}
}

// TestDecodeLooseIntRange checks that an int literal inside the int64 range reads as int64 and one past it as an exact *big.Int, that
// a literal with a fraction or an exponent reads as float64, and that a literal past 4300 digits fails with a ValueError that is not
// a DecodeError, like the Python digit limit.
func TestDecodeLooseIntRange(t *testing.T) {
	for text, want := range map[string]int64{"9223372036854775807": math.MaxInt64, "-9223372036854775808": math.MinInt64, "-0": 0,
		"42": 42} {
		if got, err := DecodeLoose([]byte(text)); err != nil || got != any(want) {
			t.Errorf("%s decodes to %T %v (%v), want int64 %d", text, got, got, err, want)
		}
	}
	for _, text := range []string{"9223372036854775808", "-9223372036854775809", "123456789012345678901234567890",
		strings.Repeat("9", maxDigits), "-" + strings.Repeat("9", maxDigits)} {
		got, err := DecodeLoose([]byte(text))
		if n, ok := got.(*big.Int); err != nil || !ok || n.String() != text {
			t.Errorf("%.40s decodes to %T (%v), want the exact *big.Int", text, got, err)
		}
	}
	for text, want := range map[string]float64{"1.0": 1, "1E5": 100000, "-2.5e-3": -0.0025, "0e0": 0} {
		if got, err := DecodeLoose([]byte(text)); err != nil || got != any(want) {
			t.Errorf("%s decodes to %T %v (%v), want float64 %v", text, got, got, err, want)
		}
	}
	for _, text := range []string{strings.Repeat("9", maxDigits+1), "-" + strings.Repeat("9", maxDigits+1),
		"[" + strings.Repeat("1", 5000) + "]"} {
		var refused *DecodeError
		if _, err := DecodeLoose([]byte(text)); !errors.Is(err, ErrValue) || errors.As(err, &refused) {
			t.Errorf("a %d byte int literal decodes with %v, want ErrValue without a DecodeError", len(text), err)
		}
	}
}

// TestDecodeLooseRefusals checks that the text json.loads refuses fails with a DecodeError that matches ErrValue.
func TestDecodeLooseRefusals(t *testing.T) {
	for _, text := range []string{"", " ", "{nope", "[1,]", `{"a": 1,}`, "01", "1.", ".5", "+1", "[1 2]", `{"a" 1}`, `{1: 2}`,
		`"\x"`, `"\u12"`, `"\u12g4"`, "\"a\nb\"", "\ufeff{}", "tru", "[", `"abc`, `"abc\`, "1 2", "[1,,2]", "{,}"} {
		var refused *DecodeError
		if _, err := DecodeLoose([]byte(text)); !errors.As(err, &refused) || !errors.Is(err, ErrValue) {
			t.Errorf("%q decodes with %v, want a DecodeError", text, err)
		}
	}
}

// TestDecodeLooseDepth checks that lists nested 10000 deep read, write and compare, and that one more level of lists or objects
// fails with ErrDepth and not with ErrValue.
func TestDecodeLooseDepth(t *testing.T) {
	deep := strings.Repeat("[", maxDepth) + strings.Repeat("]", maxDepth)
	v, err := DecodeLoose([]byte(deep))
	if err != nil {
		t.Fatalf("lists nested %d deep decode with %v", maxDepth, err)
	}
	if got, err := Dumps(v, Style{Compact: true}); err != nil || string(got) != deep {
		t.Errorf("Dumps writes the deepest lists with %v, want the decoded text", err)
	}
	if !Equal(v, v) {
		t.Errorf("the deepest lists do not equal themselves")
	}
	objects := strings.Repeat(`{"a":`, maxDepth+1) + "1" + strings.Repeat("}", maxDepth+1)
	for _, text := range []string{"[" + deep + "]", objects} {
		if _, err := DecodeLoose([]byte(text)); !errors.Is(err, ErrDepth) || errors.Is(err, ErrValue) {
			t.Errorf("nesting %d deep decodes with %v, want ErrDepth", maxDepth+1, err)
		}
	}
}

// TestDecodeLooseObjectsAndText checks that a repeated key keeps its first place and takes its last value, that escapes decode like
// json.loads decodes them, that a surrogate pair joins into one character, and that a lone surrogate or a byte that is not UTF-8
// comes out in the three-byte surrogate form.
func TestDecodeLooseObjectsAndText(t *testing.T) {
	got, err := DecodeLoose([]byte(`{"b": 1, "a": 2, "b": 3}`))
	o, _ := got.(*Object)
	if err != nil || !slices.Equal(o.Keys(), []string{"b", "a"}) || o.Value("b") != any(int64(3)) {
		t.Errorf("a repeated key decodes to %v (%v), want keys b and a with b at 3", got, err)
	}
	for text, want := range map[string]string{
		`"\u00e9\ud83d\ude00"`: "é😀",
		`"\ud800"`:             "\xed\xa0\x80",
		`"\ud83dx"`:            "\xed\xa0\xbdx",
		`"\udc00\ud800"`:       "\xed\xb0\x80\xed\xa0\x80",
		`"\ud800\ud800\udc00"`: "\xed\xa0\x80\U00010000",
		`"\/\b\f\n\r\t\"\\"`:   "/\b\f\n\r\t\"\\",
		"\"\xff\"":             "\xed\xb3\xbf",
		"\"é\x7f\"":            "é\x7f",
	} {
		if got, err := DecodeLoose([]byte(text)); err != nil || got != any(want) {
			t.Errorf("%q decodes to %q (%v), want %q", text, got, err, want)
		}
	}
}

type tagged struct {
	Name string `json:"name"`
}

// TestDumpsLayout checks the json.dumps layout for each style, ints at any size, floats in their Python repr, json.Number values
// written the way json.loads reads them, text escapes, and the values json.dumps refuses.
func TestDumpsLayout(t *testing.T) {
	value := NewObject("b", []any{1.5, "é", nil, true}, "a", 1, "c", map[string]any{"y": false, "x": "😀"})
	for style, want := range map[Style]string{
		{}:                             `{"b": [1.5, "\u00e9", null, true], "a": 1, "c": {"x": "\ud83d\ude00", "y": false}}`,
		{Compact: true}:                `{"b":[1.5,"\u00e9",null,true],"a":1,"c":{"x":"\ud83d\ude00","y":false}}`,
		{Compact: true, Unicode: true}: `{"b":[1.5,"é",null,true],"a":1,"c":{"x":"😀","y":false}}`,
		{Sorted: true}:                 `{"a": 1, "b": [1.5, "\u00e9", null, true], "c": {"x": "\ud83d\ude00", "y": false}}`,
	} {
		if got, err := Dumps(value, style); err != nil || string(got) != want {
			t.Errorf("Dumps with %+v writes %s (%v), want %s", style, got, err, want)
		}
	}
	two100 := new(big.Int).Lsh(big.NewInt(1), 100)
	for _, c := range []struct {
		v    any
		want string
	}{
		{1e16, "1e+16"}, {1e-5, "1e-05"}, {0.0001, "0.0001"}, {1.0, "1.0"}, {1e300, "1e+300"}, {5e-324, "5e-324"},
		{123456789.0, "123456789.0"}, {0.1, "0.1"}, {1.5e-7, "1.5e-07"}, {9999999999999998.0, "9999999999999998.0"},
		{1e15, "1000000000000000.0"}, {12345.678, "12345.678"}, {-2.5, "-2.5"}, {1.7976931348623157e308, "1.7976931348623157e+308"},
		{math.Copysign(0, -1), "-0.0"}, {0.0, "0.0"}, {math.NaN(), "NaN"}, {math.Inf(1), "Infinity"}, {math.Inf(-1), "-Infinity"},
		{int64(math.MinInt64), "-9223372036854775808"}, {uint64(math.MaxUint64), "18446744073709551615"},
		{two100, "1267650600228229401496703205376"}, {true, "true"}, {nil, "null"},
		{json.Number("1.50"), "1.5"}, {json.Number("1E5"), "100000.0"}, {json.Number("-0"), "0"}, {json.Number("1e400"), "Infinity"},
		{json.Number("-0.0"), "-0.0"}, {json.Number("99999999999999999999"), "99999999999999999999"},
		{"a\"b\\c\n\t\x01\x7f é 😀", `"a\"b\\c\n\t\u0001\u007f \u00e9 \ud83d\ude00"`}, {"\xed\xa0\x80", `"\ud800"`},
		{"\xff", `"\udcff"`}, {NewObject("_branched_from", "p"), `{"_branched_from": "p"}`},
		{json.RawMessage(`{"z": 1, "a": [2.50]}`), `{"z": 1, "a": [2.5]}`}, {tagged{Name: "x"}, `{"name": "x"}`},
		{[]string{"a"}, `["a"]`}, {map[string]string{}, `{}`}, {[]any{}, `[]`},
	} {
		if got, err := Dumps(c.v, Style{}); err != nil || string(got) != c.want {
			t.Errorf("Dumps writes %#v as %s (%v), want %s", c.v, got, err, c.want)
		}
	}
	if got, err := Dumps("a\"\x01\x7f é 😀\xed\xa0\x80", Style{Unicode: true}); err != nil ||
		string(got) != "\"a\\\"\\u0001\x7f é 😀\xed\xa0\x80\"" {
		t.Errorf("Dumps with Unicode writes %q (%v), want text past ASCII unescaped", got, err)
	}
	huge, _ := new(big.Int).SetString(strings.Repeat("9", maxDigits+1), 10)
	for _, c := range []struct {
		v    any
		kind error
	}{{[]byte("raw"), ErrType}, {NewObject("a", []byte("x")), ErrType}, {[2]byte{}, ErrType}, {[]any{func() {}}, ErrType},
		{huge, ErrValue}} {
		if _, err := Dumps(c.v, Style{}); !errors.Is(err, c.kind) {
			t.Errorf("Dumps writes %T with %v, want %v", c.v, err, c.kind)
		}
	}
	text := `{"a":[1,2.5,"x",-0.0,1e+16,-9223372036854775809],"b":{"c":null,"d":true}}`
	v, err := DecodeLoose([]byte(text))
	if got, dumped := Dumps(v, Style{Compact: true, Unicode: true}); err != nil || dumped != nil || string(got) != text {
		t.Errorf("%s comes back as %s (%v, %v)", text, got, err, dumped)
	}
}

// TestWriterFloatsLikeDumps checks that Encode and Indent, whose text is the text of json.dumps and json.dump, write each float as
// Dumps does: the Python repr, with an exponent of at least two digits below 1e-4 and from 1e16 up, and NaN, Infinity and -Infinity. A
// float32 comes out as the Python float of the same value. MarshalJSON, whose text encoding/json checks, writes null for what is no
// finite number, and Text writes a float the way Python's str does.
func TestWriterFloatsLikeDumps(t *testing.T) {
	writers := map[string]func(any) ([]byte, error){"Encode": Encode, "Indent": func(v any) ([]byte, error) { return Indent(v, true) }}
	for _, c := range []struct {
		v    float64
		want string
	}{
		{1e16, "1e+16"}, {1e-5, "1e-05"}, {0.0001, "0.0001"}, {1.0, "1.0"}, {1e300, "1e+300"}, {5e-324, "5e-324"},
		{123456789.0, "123456789.0"}, {0.1, "0.1"}, {1.5e-7, "1.5e-07"}, {9999999999999998.0, "9999999999999998.0"},
		{1e15, "1000000000000000.0"}, {12345.678, "12345.678"}, {-2.5, "-2.5"}, {1.7976931348623157e308, "1.7976931348623157e+308"},
		{math.Copysign(0, -1), "-0.0"}, {0.0, "0.0"}, {math.NaN(), "NaN"}, {math.Inf(1), "Infinity"}, {math.Inf(-1), "-Infinity"},
		{1e20, "1e+20"}, {2e-6, "2e-06"}, {1733692800.5, "1733692800.5"}, {-1e-300, "-1e-300"},
	} {
		for name, write := range writers {
			if got, err := write(c.v); err != nil || string(got) != c.want {
				t.Errorf("%s writes %v as %s (%v), want %s", name, c.v, got, err, c.want)
			}
		}
		if dumped, err := Dumps(c.v, Style{}); err != nil || string(dumped) != c.want {
			t.Errorf("Dumps writes %v as %s (%v), want %s", c.v, dumped, err, c.want)
		}
	}
	for _, f := range []float32{0.1, 1e-7, 3e20, 1.5, float32(math.Inf(-1))} {
		want, err := Dumps(f, Style{})
		if err != nil {
			t.Fatal(err)
		}
		for name, write := range writers {
			if got, err := write(f); err != nil || string(got) != string(want) {
				t.Errorf("%s writes the float32 %v as %s (%v), want %s as Dumps writes it", name, f, got, err, want)
			}
		}
	}
	nested := NewObject("at", 1733692800.5, "small", 1e-05, "list", []any{1e16, math.NaN()})
	if got, err := Encode(nested); err != nil || string(got) != `{"at": 1733692800.5, "small": 1e-05, "list": [1e+16, NaN]}` {
		t.Errorf("Encode writes the nested floats as %s (%v)", got, err)
	}
	if got, err := Indent(nested, false); err != nil ||
		string(got) != "{\n  \"at\": 1733692800.5,\n  \"small\": 1e-05,\n  \"list\": [\n    1e+16,\n    NaN\n  ]\n}" {
		t.Errorf("Indent writes the nested floats as %s (%v)", got, err)
	}
	if got, err := json.Marshal(NewObject("a", math.NaN(), "b", math.Inf(-1), "c", 1e-05, "d", 1e16)); err != nil ||
		string(got) != `{"a":null,"b":null,"c":1e-05,"d":1e+16}` {
		t.Errorf("encoding/json writes the object as %s (%v), want null for what is no finite number", got, err)
	}
	for _, c := range []struct {
		v    any
		want string
	}{{1e-05, "1e-05"}, {1e16, "1e+16"}, {2.0, "2.0"}, {math.NaN(), "nan"}, {math.Inf(1), "inf"}, {math.Inf(-1), "-inf"},
		{float32(0.5), "0.5"}, {[]any{1.0, math.Inf(1)}, "[1.0, inf]"}, {NewObject("x", 1e-07), "{'x': 1e-07}"}} {
		if got := Text(c.v); got != c.want {
			t.Errorf("Text writes %#v as %s, want %s", c.v, got, c.want)
		}
	}
}

// TestCompactSize checks the UTF-8 byte length of the compact json.dumps text, and that a lone surrogate fails with ErrValue the
// way its UTF-8 encode fails in Python.
func TestCompactSize(t *testing.T) {
	for _, c := range []struct {
		v    any
		want int
	}{{NewObject("a", "é"), 10}, {[]any{new(big.Int).Lsh(big.NewInt(1), 64)}, 22}, {"x", 3}, {math.NaN(), 3}, {[]any{math.Inf(-1)}, 11},
		{NewObject("a", []any{int64(1), nil}), 14}} {
		if got, err := CompactSize(c.v); err != nil || got != c.want {
			t.Errorf("CompactSize gives %d (%v) for %#v, want %d", got, err, c.v, c.want)
		}
	}
	for _, v := range []any{NewObject("a", "\xed\xa0\x80"), "\xff", []any{[]byte("x")}} {
		if _, err := CompactSize(v); err == nil {
			t.Errorf("CompactSize measures %q, want a failure", v)
		}
	}
	if _, err := CompactSize("\xed\xa0\x80"); !errors.Is(err, ErrValue) {
		t.Errorf("CompactSize fails on a lone surrogate with %v, want ErrValue", err)
	}
}

// TestPyInt checks the Python int() rules for bools, ints, floats and text, the 64-bit edges, and each failure kind.
func TestPyInt(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{"3", "3"}, {" 12 ", "12"}, {"-1_000", "-1000"}, {"\u0663", "3"}, {"\u00a012\u2003", "12"}, {"+7", "7"}, {"007", "7"},
		{"\t-0\n", "0"}, {3.7, "3"}, {-3.7, "-3"}, {1e20, "100000000000000000000"}, {true, "1"}, {false, "0"}, {int64(-5), "-5"},
		{json.Number("9223372036854775808"), "9223372036854775808"}, {json.Number("2.9"), "2"},
		{uint64(math.MaxUint64), "18446744073709551615"}, {"-9223372036854775809", "-9223372036854775809"},
		{strings.Repeat("7", maxDigits), strings.Repeat("7", maxDigits)},
	} {
		if got, err := PyInt(c.v); err != nil || got.String() != c.want {
			t.Errorf("PyInt(%#v) gives %v (%v), want %.40s", c.v, got, err, c.want)
		}
	}
	for _, c := range []struct {
		v    any
		kind error
	}{
		{"seven", ErrValue}, {"3.7", ErrValue}, {"1e3", ErrValue}, {"", ErrValue}, {" ", ErrValue}, {"_1", ErrValue}, {"1_", ErrValue},
		{"1__0", ErrValue}, {"- 1", ErrValue}, {"0x10", ErrValue}, {"\x1c5", ErrValue}, {"\xff", ErrValue}, {"+", ErrValue},
		{math.NaN(), ErrValue}, {strings.Repeat("7", maxDigits+1), ErrValue}, {math.Inf(1), ErrOverflow},
		{json.Number("1e400"), ErrOverflow}, {nil, ErrType}, {[]any{}, ErrType}, {NewObject(), ErrType},
	} {
		if _, err := PyInt(c.v); !errors.Is(err, c.kind) {
			t.Errorf("PyInt(%.40q) fails with %v, want %v", c.v, err, c.kind)
		}
	}
}

// TestPyFloat checks the Python float() rules for bools, ints and text, the infinities and NaN in text, rounding past 2^53, and each
// failure kind.
func TestPyFloat(t *testing.T) {
	beyond := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 53), big.NewInt(1))
	for _, c := range []struct {
		v    any
		want float64
	}{
		{"1700000000", 1.7e9}, {" 1e3 ", 1000}, {"1_0.5", 10.5}, {"-.5", -0.5}, {"1.", 1}, {"inf", math.Inf(1)},
		{"-Infinity", math.Inf(-1)}, {"nAn", math.NaN()}, {"+nan", math.NaN()}, {"1e400", math.Inf(1)}, {"\u0661.5", 1.5},
		{"+1E-2", 0.01}, {"1e1_0", 1e10}, {true, 1}, {int64(5), 5}, {5e12, 5e12}, {json.Number("12"), 12}, {beyond, 9007199254740992},
	} {
		if got, err := PyFloat(c.v); err != nil || !same(got, c.want) {
			t.Errorf("PyFloat(%#v) gives %v (%v), want %v", c.v, got, err, c.want)
		}
	}
	for _, c := range []struct {
		v    any
		kind error
	}{
		{"soon", ErrValue}, {"", ErrValue}, {"abc", ErrValue}, {"0x10", ErrValue}, {"1e", ErrValue}, {"e5", ErrValue}, {".", ErrValue},
		{"1_.0", ErrValue}, {"in_f", ErrValue}, {"--1", ErrValue}, {"1 2", ErrValue}, {"infinit", ErrValue}, {"-", ErrValue},
		{new(big.Int).Exp(big.NewInt(10), big.NewInt(400), nil), ErrOverflow}, {nil, ErrType}, {[]any{}, ErrType},
	} {
		if _, err := PyFloat(c.v); !errors.Is(err, c.kind) {
			t.Errorf("PyFloat(%v) fails with %v, want %v", c.v, err, c.kind)
		}
	}
}

// TestPyStr checks the Python str() text for each kind, quotes inside lists and objects, bytes and PyStrip.
func TestPyStr(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{
		{"x", "x"}, {nil, "None"}, {true, "True"}, {int64(5), "5"}, {1e16, "1e+16"}, {math.NaN(), "nan"}, {math.Inf(-1), "-inf"},
		{2.0, "2.0"}, {[]any{int64(1), "a", nil, 0.5}, "[1, 'a', None, 0.5]"}, {NewObject("a", 1.5, "b", "it's"), `{'a': 1.5, 'b': "it's"}`},
		{[]any{"\n\t\\'\"", "é\u00a0\x7f\U0001F600", "\xed\xa0\x80"}, `['\n\t\\\'"', 'é\xa0\x7f😀', '\ud800']`},
		{[]byte("it's\x00"), `b"it's\x00"`}, {map[string]any{"b": 1, "a": json.Number("1E2")}, "{'a': 100.0, 'b': 1}"},
		{new(big.Int).Lsh(big.NewInt(1), 70), "1180591620717411303424"},
	} {
		if got, err := PyStr(c.v); err != nil || got != c.want {
			t.Errorf("PyStr(%#v) gives %s (%v), want %s", c.v, got, err, c.want)
		}
	}
	huge, _ := new(big.Int).SetString(strings.Repeat("9", maxDigits+1), 10)
	if _, err := PyStr(huge); !errors.Is(err, ErrValue) {
		t.Errorf("PyStr fails on an int past %d digits with %v, want ErrValue", maxDigits, err)
	}
	for text, want := range map[string]string{" \t\x1c\u00a0id\u3000\x1f\n": "id", "\x00id": "\x00id", "": ""} {
		if got := PyStrip(text); got != want {
			t.Errorf("PyStrip(%q) gives %q, want %q", text, got, want)
		}
	}
}

type (
	named int32
	label string
)

// TestKindOf checks the Python type found for each Go type, named types and pointers included.
func TestKindOf(t *testing.T) {
	var nothing *int
	five := int64(5)
	for _, c := range []struct {
		v    any
		want Kind
	}{
		{nil, KindNone}, {nothing, KindNone}, {(*Object)(nil), KindNone}, {(*big.Int)(nil), KindNone}, {true, KindBool},
		{named(3), KindInt}, {&five, KindInt}, {uint64(math.MaxUint64), KindInt}, {new(big.Int), KindInt}, {json.Number("1"), KindInt},
		{json.Number("1.0"), KindFloat}, {json.Number("1e2"), KindFloat}, {json.Number("x"), KindOther}, {float32(1), KindFloat},
		{label("a"), KindStr}, {[]string{"a"}, KindList}, {[2]int{}, KindList}, {map[string]int{}, KindDict}, {NewObject(), KindDict},
		{[]byte("a"), KindOther}, {[3]byte{}, KindOther}, {map[int]string{}, KindOther}, {struct{}{}, KindOther}, {func() {}, KindOther},
	} {
		if got := KindOf(c.v); got != c.want {
			t.Errorf("KindOf(%T) gives %d, want %d", c.v, got, c.want)
		}
	}
}

// TestEqual checks Python == across bools, ints and floats, text by code points, lists in order and objects in any key order, the
// NaN json.loads shares between list items and object values, and the exact compare between big ints and floats.
func TestEqual(t *testing.T) {
	decoded := func(text string) any {
		v, err := DecodeLoose([]byte(text))
		if err != nil {
			t.Fatalf("%s decodes with %v", text, err)
		}
		return v
	}
	two63 := new(big.Int).Lsh(big.NewInt(1), 63)
	beyond := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 53), big.NewInt(1))
	for _, pair := range [][2]any{
		{int64(1), 1.0}, {true, int64(1)}, {true, 1.0}, {false, 0.0}, {int64(0), math.Copysign(0, -1)}, {"a", "a"}, {nil, nil},
		{[]any{"a", int64(1)}, []any{"a", 1.0}}, {[]string{"a"}, []any{"a"}},
		{NewObject("a", 1, "b", 2), map[string]any{"b": 2.0, "a": true}}, {two63, 9223372036854775808.0},
		{json.Number("1.0"), int64(1)}, {"\xff", "\xed\xb3\xbf"}, {NewObject("\xff", 1), NewObject("\xed\xb3\xbf", 1)},
		{decoded(`[NaN]`), decoded(`[NaN]`)}, {decoded(`{"a": {"b": NaN}}`), decoded(`{"a": {"b": NaN}}`)},
		{decoded(`{"b": [1, 2.0], "a": null}`), decoded(`{"a": null, "b": [1.0, 2]}`)}, {decoded(`1e400`), math.Inf(1)},
		{decoded(`{"PATH": "/bin"}`), map[string]string{"PATH": "/bin"}},
	} {
		if !Equal(pair[0], pair[1]) || !Equal(pair[1], pair[0]) {
			t.Errorf("%#v and %#v compare unequal, want equal", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]any{
		{math.NaN(), math.NaN()}, {decoded(`NaN`), decoded(`NaN`)}, {"1", int64(1)}, {nil, false},
		{[]any{int64(1), int64(2)}, []any{int64(2), int64(1)}}, {NewObject("a", 1), NewObject("a", 1, "b", 2)},
		{beyond, float64(1 << 53)}, {[]any{}, NewObject()}, {math.Inf(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(400), nil)},
		{int64(1), 1.5}, {[]byte("a"), []byte("a")}, {NewObject("a", nil), NewObject("b", nil)}, {"é", "e\u0301"},
		{decoded(`{"PATH": "/bin"}`), map[string]string{"PATH": "/usr/bin"}},
	} {
		if Equal(pair[0], pair[1]) || Equal(pair[1], pair[0]) {
			t.Errorf("%#v and %#v compare equal, want unequal", pair[0], pair[1])
		}
	}
}
