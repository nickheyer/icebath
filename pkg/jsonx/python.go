package jsonx

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxDigits caps the decimal digits Python converts between an int and text, sys.int_info.default_max_str_digits
	maxDigits = 4300
	// maxDepth caps how deep lists and objects nest, the same cap encoding/json and Decode apply
	maxDepth = 10000
)

var (
	// ErrValue matches every failure Python raises as ValueError: JSON text that does not parse, an int with more than 4300 digits,
	// text that is not a number, and text with a lone surrogate on its way to UTF-8
	ErrValue = errors.New("The value does not convert.")
	// ErrType matches every failure Python raises as TypeError: a conversion given a value of a type it does not take
	ErrType = errors.New("The conversion does not take a value of this type.")
	// ErrOverflow matches every failure Python raises as OverflowError: an infinity converted to an int, and an int past the float
	// range converted to a float
	ErrOverflow = errors.New("The number is out of range for the conversion.")
	// ErrDepth reports lists and objects nested more than 10000 levels deep, where Python raises RecursionError
	ErrDepth = errors.New("Lists and objects nest deeper than 10000 levels.")
)

// failure is an error with its own sentence. errors.Is matches it against its kind, one of the errors above, and errors.As reaches the
// error behind it when there is one.
type failure struct {
	kind  error
	text  string
	cause error
}

func (f *failure) Error() string { return f.text }

// Unwrap returns the kind, and the error behind the failure when there is one.
func (f *failure) Unwrap() []error {
	if f.cause == nil {
		return []error{f.kind}
	}
	return []error{f.kind, f.cause}
}

// DecodeError reports JSON text that DecodeLoose cannot parse, where Python raises JSONDecodeError. errors.Is matches it against
// ErrValue, because JSONDecodeError is a ValueError.
type DecodeError struct {
	Problem string // what the text has at Offset, worded to follow "has"
	Offset  int    // byte offset into the text
}

// Error returns the problem and its offset as a sentence.
func (e *DecodeError) Error() string {
	return "The JSON text has " + e.Problem + " at byte " + strconv.Itoa(e.Offset) + "."
}

// Unwrap returns ErrValue.
func (e *DecodeError) Unwrap() error { return ErrValue }

// Kind identifies the Python type that KindOf finds for a Go value.
type Kind uint8

// KindOther covers every Go value with no Python JSON type, and each kind after it covers one Python type that json.loads returns.
const (
	KindOther Kind = iota // a Go value with no Python JSON type: bytes, a struct, a channel or a function
	KindNone              // nil and a nil pointer
	KindBool              // bool
	KindInt               // every Go integer type, *big.Int, and a json.Number without a fraction or an exponent
	KindFloat             // float32, float64, and a json.Number with a fraction or an exponent
	KindStr               // string
	KindList              // a slice or an array of anything but bytes
	KindDict              // *Object, and a map with string keys
)

// KindOf returns the Python type for v. A named Go type reads as its underlying type, and a pointer or an interface reads as its
// target value.
func KindOf(v any) Kind {
	return classify(v).kind
}

// pyValue is a Go value read as a Python value.
type pyValue struct {
	kind  Kind
	whole int64    // a bool as 0 or 1, or an int inside the int64 range
	large *big.Int // an int past the int64 range, nil otherwise
	float float64  // a float
	text  string   // a str
	inner any      // a list, a dict, or a value with no Python type, read through pointers and interfaces
}

// exact returns a bool or an int as a big integer.
func (p pyValue) exact() *big.Int {
	if p.large != nil {
		return p.large
	}
	return big.NewInt(p.whole)
}

// numeric reports whether p is a bool, an int or a float, the three types Python compares by value.
func (p pyValue) numeric() bool {
	return p.kind == KindBool || p.kind == KindInt || p.kind == KindFloat
}

// classify reads v as a Python value. It follows Go pointers and interfaces, and reads a named Go type like its underlying type.
func classify(v any) pyValue {
	for range maxDepth {
		switch x := v.(type) {
		case nil:
			return pyValue{kind: KindNone}
		case bool:
			if x {
				return pyValue{kind: KindBool, whole: 1}
			}
			return pyValue{kind: KindBool}
		case string:
			return pyValue{kind: KindStr, text: x}
		case int:
			return pyValue{kind: KindInt, whole: int64(x)}
		case int8:
			return pyValue{kind: KindInt, whole: int64(x)}
		case int16:
			return pyValue{kind: KindInt, whole: int64(x)}
		case int32:
			return pyValue{kind: KindInt, whole: int64(x)}
		case int64:
			return pyValue{kind: KindInt, whole: x}
		case uint:
			return unsigned(uint64(x))
		case uint8:
			return pyValue{kind: KindInt, whole: int64(x)}
		case uint16:
			return pyValue{kind: KindInt, whole: int64(x)}
		case uint32:
			return pyValue{kind: KindInt, whole: int64(x)}
		case uint64:
			return unsigned(x)
		case uintptr:
			return unsigned(uint64(x))
		case *big.Int:
			if x == nil {
				return pyValue{kind: KindNone}
			}
			if x.IsInt64() {
				return pyValue{kind: KindInt, whole: x.Int64()}
			}
			return pyValue{kind: KindInt, large: x}
		case float32:
			return pyValue{kind: KindFloat, float: float64(x)}
		case float64:
			return pyValue{kind: KindFloat, float: x}
		case json.Number:
			return number(string(x))
		case *Object:
			if x == nil {
				return pyValue{kind: KindNone}
			}
			return pyValue{kind: KindDict, inner: x}
		case []any, []string, []*Object, []map[string]any:
			return pyValue{kind: KindList, inner: x}
		case map[string]any, map[string]string:
			return pyValue{kind: KindDict, inner: x}
		case []byte:
			return pyValue{kind: KindOther, inner: x}
		}
		r := reflect.ValueOf(v)
		switch r.Kind() {
		case reflect.Pointer, reflect.Interface:
			if r.IsNil() {
				return pyValue{kind: KindNone}
			}
			v = r.Elem().Interface()
			continue
		case reflect.Bool:
			return classify(r.Bool())
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return pyValue{kind: KindInt, whole: r.Int()}
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return unsigned(r.Uint())
		case reflect.Float32, reflect.Float64:
			return pyValue{kind: KindFloat, float: r.Float()}
		case reflect.String:
			return pyValue{kind: KindStr, text: r.String()}
		case reflect.Slice, reflect.Array:
			if r.Type().Elem().Kind() != reflect.Uint8 {
				return pyValue{kind: KindList, inner: v}
			}
		case reflect.Map:
			if r.Type().Key().Kind() == reflect.String {
				return pyValue{kind: KindDict, inner: v}
			}
		}
		return pyValue{kind: KindOther, inner: v}
	}
	return pyValue{kind: KindOther, inner: v}
}

// unsigned reads a Go unsigned integer as a Python int.
func unsigned(u uint64) pyValue {
	if u <= math.MaxInt64 {
		return pyValue{kind: KindInt, whole: int64(u)}
	}
	return pyValue{kind: KindInt, large: new(big.Int).SetUint64(u)}
}

// number reads a json.Number like json.loads reads its text: an int without a fraction or an exponent, a float with either, and a
// value with no Python type when the text is not a JSON number.
func number(s string) pyValue {
	end, fraction, ok := literal(s, 0)
	switch {
	case !ok || end != len(s):
		return pyValue{kind: KindOther, inner: json.Number(s)}
	case fraction:
		f, _ := strconv.ParseFloat(s, 64)
		return pyValue{kind: KindFloat, float: f}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return pyValue{kind: KindInt, whole: n}
	}
	n, _ := new(big.Int).SetString(s, 10)
	return pyValue{kind: KindInt, large: n}
}

// items returns the items in a value that classify reads as a list.
func items(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []*Object:
		out := make([]any, len(x))
		for i, o := range x {
			out[i] = o
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out
	}
	r := reflect.ValueOf(v)
	out := make([]any, r.Len())
	for i := range out {
		out[i] = r.Index(i).Interface()
	}
	return out
}

// entries returns the keys in a value that classify reads as a dict, in the dict order, and a lookup for the value at a key. A Go map
// has no order, so its keys come sorted.
func entries(v any) ([]string, func(string) (any, bool)) {
	switch x := v.(type) {
	case *Object:
		return x.keys, x.Get
	case map[string]any:
		return sorted(x), func(key string) (any, bool) {
			value, ok := x[key]
			return value, ok
		}
	case map[string]string:
		return sorted(x), func(key string) (any, bool) {
			value, ok := x[key]
			return value, ok
		}
	}
	r := reflect.ValueOf(v)
	keys := make([]string, 0, r.Len())
	for _, key := range r.MapKeys() {
		keys = append(keys, key.String())
	}
	order(keys)
	return keys, func(key string) (any, bool) {
		value := r.MapIndex(reflect.ValueOf(key).Convert(r.Type().Key()))
		if !value.IsValid() {
			return nil, false
		}
		return value.Interface(), true
	}
}

// sorted returns the map keys in code point order.
func sorted[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	order(keys)
	return keys
}

// order sorts keys in code point order, which matches the Python str order.
func order(keys []string) {
	slices.SortStableFunc(keys, func(a, b string) int { return strings.Compare(canonical(a), canonical(b)) })
}

// pyRune decodes the first code point in s: a UTF-8 character, a lone surrogate in its three-byte form, or U+DC00 plus a byte that is
// neither, like the Python surrogateescape decoding.
func pyRune(s string) (rune, int) {
	r, n := utf8.DecodeRuneInString(s)
	if r != utf8.RuneError || n != 1 {
		return r, n
	}
	if len(s) >= 3 && s[0] == 0xed && s[1] >= 0xa0 && s[1] <= 0xbf && s[2] >= 0x80 && s[2] <= 0xbf {
		return 0xd000 | rune(s[1]&0x3f)<<6 | rune(s[2]&0x3f), 3
	}
	return 0xdc00 + rune(s[0]), 1
}

// appendCode appends r in UTF-8, and a lone surrogate in the same three-byte form.
func appendCode(b []byte, r rune) []byte {
	if r >= 0xd800 && r <= 0xdfff {
		return append(b, 0xed, byte(0x80|r>>6&0x3f), byte(0x80|r&0x3f))
	}
	return utf8.AppendRune(b, r)
}

// canonical returns s with each byte that is neither UTF-8 nor part of a three-byte lone surrogate replaced by the three-byte form for
// U+DC00 plus the byte. Two strings with the same Python code points then have the same bytes.
func canonical(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	b := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		r, n := pyRune(s[i:])
		b = appendCode(b, r)
		i += n
	}
	return string(b)
}

// DecodeLoose reads JSON text the way Python's json.loads reads a str. An object comes back as an *Object, with each key in the place
// it first had and with its last value. A list comes back as []any, an int as int64 or, past the int64 range, as *big.Int, a float as
// float64 and text as a string. The NaN, Infinity and -Infinity literals give their float values, and a float literal past the float
// range gives an infinity. A \u escape for a lone surrogate gives the three bytes UTF-8 would use for that code point, and a byte in a
// string literal that is not UTF-8 gives U+DC00 plus the byte, like the Python surrogateescape decoding. Text that does not parse
// fails with a *DecodeError, an int literal with more than 4300 digits fails with ErrValue, and lists and objects nested more than
// 10000 levels deep fail with ErrDepth.
func DecodeLoose(data []byte) (any, error) {
	d := &decoder{s: string(data)}
	if strings.HasPrefix(d.s, "\xef\xbb\xbf") {
		return nil, d.fail("a byte order mark")
	}
	d.space()
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	d.space()
	if d.i < len(d.s) {
		return nil, d.fail("extra data after the value")
	}
	return v, nil
}

// decoder reads one JSON text from its start.
type decoder struct {
	s string // the text
	i int    // offset into s for the next character
}

// fail returns a *DecodeError for the problem at the current offset.
func (d *decoder) fail(problem string) error {
	return &DecodeError{Problem: problem, Offset: d.i}
}

// space skips the JSON whitespace at the current offset: spaces, tabs, newlines and carriage returns.
func (d *decoder) space() {
	for d.i < len(d.s) && (d.s[d.i] == ' ' || d.s[d.i] == '\t' || d.s[d.i] == '\n' || d.s[d.i] == '\r') {
		d.i++
	}
}

// value reads the value at the current offset, inside depth lists and objects.
func (d *decoder) value(depth int) (any, error) {
	rest := d.s[d.i:]
	switch {
	case rest == "":
		return nil, d.fail("no value")
	case rest[0] == '"':
		d.i++
		return d.text()
	case rest[0] == '{':
		return d.object(depth + 1)
	case rest[0] == '[':
		return d.list(depth + 1)
	case strings.HasPrefix(rest, "null"):
		d.i += 4
		return nil, nil
	case strings.HasPrefix(rest, "true"):
		d.i += 4
		return true, nil
	case strings.HasPrefix(rest, "false"):
		d.i += 5
		return false, nil
	case strings.HasPrefix(rest, "NaN"):
		d.i += 3
		return math.NaN(), nil
	case strings.HasPrefix(rest, "Infinity"):
		d.i += 8
		return math.Inf(1), nil
	case strings.HasPrefix(rest, "-Infinity"):
		d.i += 9
		return math.Inf(-1), nil
	}
	end, fraction, ok := literal(d.s, d.i)
	if !ok {
		return nil, d.fail("no value")
	}
	text := d.s[d.i:end]
	if fraction {
		// A literal past the float range gives an infinity, the value Python's float() returns for it
		f, _ := strconv.ParseFloat(text, 64)
		d.i = end
		return f, nil
	}
	n, err := intLiteral(text)
	if err != nil {
		return nil, err
	}
	d.i = end
	return n, nil
}

// text reads the rest of a string literal after its opening quote.
func (d *decoder) text() (string, error) {
	start := d.i - 1
	var b []byte
	from := d.i
	for d.i < len(d.s) {
		c := d.s[d.i]
		switch {
		case c == '"':
			out := d.s[from:d.i]
			if b != nil {
				out = string(append(b, out...))
			}
			d.i++
			return canonical(out), nil
		case c < 0x20:
			return "", d.fail("a control character in a string")
		case c != '\\':
			d.i++
			continue
		}
		b = append(b, d.s[from:d.i]...)
		r, err := d.escape(start)
		if err != nil {
			return "", err
		}
		b = appendCode(b, r)
		from = d.i
	}
	return "", &DecodeError{Problem: "an unterminated string", Offset: start}
}

// escape reads an escape after its backslash and returns the code point. A \u escape for a high surrogate joins the \u escape for a
// low surrogate right after it into one code point, and stays a lone surrogate before anything else.
func (d *decoder) escape(start int) (rune, error) {
	at := d.i
	d.i++
	if d.i >= len(d.s) {
		return 0, &DecodeError{Problem: "an unterminated string", Offset: start}
	}
	c := d.s[d.i]
	switch c {
	case '"', '\\', '/':
		d.i++
		return rune(c), nil
	case 'b':
		d.i++
		return '\b', nil
	case 'f':
		d.i++
		return '\f', nil
	case 'n':
		d.i++
		return '\n', nil
	case 'r':
		d.i++
		return '\r', nil
	case 't':
		d.i++
		return '\t', nil
	case 'u':
	default:
		return 0, d.fail("an invalid escape")
	}
	r, ok := hex4(d.s, d.i+1)
	if !ok {
		return 0, &DecodeError{Problem: `an invalid \u escape`, Offset: at}
	}
	d.i += 5
	if r >= 0xd800 && r <= 0xdbff && strings.HasPrefix(d.s[d.i:], `\u`) {
		if low, ok := hex4(d.s, d.i+2); ok && low >= 0xdc00 && low <= 0xdfff {
			d.i += 6
			r = 0x10000 + (r-0xd800)<<10 + (low - 0xdc00)
		}
	}
	return r, nil
}

// hex4 reads the four hex digits at i.
func hex4(s string, i int) (rune, bool) {
	if i+4 > len(s) {
		return 0, false
	}
	var r rune
	for j := i; j < i+4; j++ {
		c := s[j]
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}

// object reads the object with its opening brace at the current offset, nested depth levels deep.
func (d *decoder) object(depth int) (any, error) {
	if depth > maxDepth {
		return nil, ErrDepth
	}
	d.i++
	o := NewObject()
	d.space()
	if d.i < len(d.s) && d.s[d.i] == '}' {
		d.i++
		return o, nil
	}
	for {
		if d.i >= len(d.s) || d.s[d.i] != '"' {
			return nil, d.fail("no quoted key")
		}
		d.i++
		key, err := d.text()
		if err != nil {
			return nil, err
		}
		d.space()
		if d.i >= len(d.s) || d.s[d.i] != ':' {
			return nil, d.fail("no colon after a key")
		}
		d.i++
		d.space()
		value, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		o.Set(key, value)
		done, err := d.next('}')
		if err != nil {
			return nil, err
		}
		if done {
			return o, nil
		}
	}
}

// list reads the list with its opening bracket at the current offset, nested depth levels deep.
func (d *decoder) list(depth int) (any, error) {
	if depth > maxDepth {
		return nil, ErrDepth
	}
	d.i++
	out := []any{}
	d.space()
	if d.i < len(d.s) && d.s[d.i] == ']' {
		d.i++
		return out, nil
	}
	for {
		value, err := d.value(depth)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
		done, err := d.next(']')
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
	}
}

// next reads what follows an item in a list or an object: the closing bracket end, and then it reports true, or a comma and the space
// after the comma. A comma right before end is the trailing comma json.loads refuses.
func (d *decoder) next(end byte) (bool, error) {
	d.space()
	if d.i < len(d.s) && d.s[d.i] == end {
		d.i++
		return true, nil
	}
	if d.i >= len(d.s) || d.s[d.i] != ',' {
		return false, d.fail("no comma between items")
	}
	comma := d.i
	d.i++
	d.space()
	if d.i < len(d.s) && d.s[d.i] == end {
		return false, &DecodeError{Problem: "a trailing comma", Offset: comma}
	}
	return false, nil
}

// literal matches the JSON number at i. It returns where the number ends, whether a fraction or an exponent makes it a float, and
// whether a number starts at i at all.
func literal(s string, i int) (int, bool, bool) {
	if i < len(s) && s[i] == '-' {
		i++
	}
	switch {
	case i < len(s) && s[i] == '0':
		i++
	case i < len(s) && s[i] >= '1' && s[i] <= '9':
		i = digitsEnd(s, i)
	default:
		return 0, false, false
	}
	fraction := false
	if i+1 < len(s) && s[i] == '.' && isDigit(s[i+1]) {
		i = digitsEnd(s, i+1)
		fraction = true
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && isDigit(s[j]) {
			i = digitsEnd(s, j)
			fraction = true
		}
	}
	return i, fraction, true
}

// digitsEnd returns where the run of ASCII digits at i ends.
func digitsEnd(s string, i int) int {
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}

// isDigit reports whether c is an ASCII digit.
func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

// intLiteral reads an int literal as int64, or as *big.Int past the int64 range.
func intLiteral(text string) (any, error) {
	if digits := len(strings.TrimPrefix(text, "-")); digits > maxDigits {
		return nil, tooLong(digits)
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, nil
	}
	n, _ := new(big.Int).SetString(text, 10)
	return n, nil
}

// tooLong returns the failure for an int with more than 4300 digits.
func tooLong(digits int) error {
	return &failure{kind: ErrValue, text: "An integer has " + strconv.Itoa(digits) + " digits, past the limit of 4300."}
}

// Style sets the json.dumps arguments for Dumps. The zero Style matches json.dumps with no arguments.
type Style struct {
	Compact bool // separators=(",", ":") in place of the default ", " and ": "
	Unicode bool // ensure_ascii=False, which writes text past ASCII in UTF-8 in place of \u escapes
	Sorted  bool // sort_keys=True, which writes object keys in code point order
}

// Dumps writes v the way Python's json.dumps writes it, with the arguments that style sets. An int comes out exact at any size, a
// finite float in its Python repr, and NaN and the infinities as NaN, Infinity and -Infinity. A json.Number comes out as the value
// json.loads reads from its text, so 1.50 becomes 1.5 and 1E5 becomes 100000.0. An *Object keeps its key order unless style sorts
// the keys, and a Go map always comes out with sorted keys. With Unicode set, a lone surrogate comes out in its three-byte form, and
// the result is then not valid UTF-8, where Python returns a str that fails to encode. Any other Go value passes through encoding/json
// first. Bytes fail with ErrType, an int with more than 4300 digits fails with ErrValue, and lists and objects nested more than 10000
// levels deep fail with ErrDepth.
func Dumps(v any, style Style) ([]byte, error) {
	d := &dumper{style: style}
	if err := d.value(v, 0); err != nil {
		return nil, err
	}
	return d.b, nil
}

// CompactSize returns the UTF-8 byte length for json.dumps(v, ensure_ascii=False, separators=(",", ":")), the size measure for an
// import entry. Text with a lone surrogate fails with ErrValue, like the encode step in Python, and any other failure comes from Dumps.
func CompactSize(v any) (int, error) {
	data, err := Dumps(v, Style{Compact: true, Unicode: true})
	if err != nil {
		return 0, err
	}
	if !utf8.Valid(data) {
		return 0, &failure{kind: ErrValue, text: "The text has a lone surrogate, which UTF-8 cannot encode."}
	}
	return len(data), nil
}

// dumper builds the text that Dumps returns.
type dumper struct {
	b     []byte
	style Style
}

// value writes v nested depth levels deep.
func (d *dumper) value(v any, depth int) error {
	if depth > maxDepth {
		return ErrDepth
	}
	p := classify(v)
	switch p.kind {
	case KindNone:
		d.b = append(d.b, "null"...)
	case KindBool:
		d.b = strconv.AppendBool(d.b, p.whole != 0)
	case KindInt:
		text, err := intRepr(p)
		if err != nil {
			return err
		}
		d.b = append(d.b, text...)
	case KindFloat:
		d.b = append(d.b, floatJSON(p.float)...)
	case KindStr:
		d.text(p.text)
	case KindList:
		return d.list(items(p.inner), depth)
	case KindDict:
		return d.dict(p.inner, depth)
	default:
		return d.other(v, p.inner, depth)
	}
	return nil
}

// text writes s quoted the way json.dumps quotes a str, with the style deciding whether text past ASCII comes out escaped.
func (d *dumper) text(s string) {
	d.b = append(d.b, '"')
	for i := 0; i < len(s); {
		r, n := pyRune(s[i:])
		i += n
		switch {
		case r == '"' || r == '\\':
			d.b = append(d.b, '\\', byte(r))
		case r == '\b':
			d.b = append(d.b, `\b`...)
		case r == '\f':
			d.b = append(d.b, `\f`...)
		case r == '\n':
			d.b = append(d.b, `\n`...)
		case r == '\r':
			d.b = append(d.b, `\r`...)
		case r == '\t':
			d.b = append(d.b, `\t`...)
		case r < 0x20:
			d.escape(r)
		case r < 0x7f || d.style.Unicode:
			d.b = appendCode(d.b, r)
		case r > 0xffff:
			r -= 0x10000
			d.escape(0xd800 + r>>10)
			d.escape(0xdc00 + r&0x3ff)
		default:
			d.escape(r)
		}
	}
	d.b = append(d.b, '"')
}

// escape writes r as a \u escape with four lowercase hex digits.
func (d *dumper) escape(r rune) {
	d.b = append(d.b, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
}

// comma writes the separator between two items.
func (d *dumper) comma() {
	d.b = append(d.b, ',')
	if !d.style.Compact {
		d.b = append(d.b, ' ')
	}
}

// colon writes the separator between a key and its value.
func (d *dumper) colon() {
	d.b = append(d.b, ':')
	if !d.style.Compact {
		d.b = append(d.b, ' ')
	}
}

// list writes the values as a list nested depth levels deep.
func (d *dumper) list(values []any, depth int) error {
	if len(values) == 0 {
		d.b = append(d.b, "[]"...)
		return nil
	}
	d.b = append(d.b, '[')
	for i, value := range values {
		if i > 0 {
			d.comma()
		}
		if err := d.value(value, depth+1); err != nil {
			return err
		}
	}
	d.b = append(d.b, ']')
	return nil
}

// dict writes a value that classify reads as a dict, nested depth levels deep.
func (d *dumper) dict(v any, depth int) error {
	keys, get := entries(v)
	if len(keys) == 0 {
		d.b = append(d.b, "{}"...)
		return nil
	}
	if d.style.Sorted {
		keys = slices.Clone(keys)
		order(keys)
	}
	d.b = append(d.b, '{')
	for i, key := range keys {
		if i > 0 {
			d.comma()
		}
		d.text(key)
		d.colon()
		value, _ := get(key)
		if err := d.value(value, depth+1); err != nil {
			return err
		}
	}
	d.b = append(d.b, '}')
	return nil
}

// other writes a Go value with no Python type. Bytes fail the way json.dumps fails on bytes, and any other value comes out as the
// value json.loads reads from its encoding/json text.
func (d *dumper) other(v, inner any, depth int) error {
	if _, ok := v.(json.Marshaler); !ok {
		if _, ok := raw(inner); ok {
			return &failure{kind: ErrType, text: "Bytes have no JSON form."}
		}
	}
	plain, err := viaJSON(v)
	if err != nil {
		return err
	}
	return d.value(plain, depth+1)
}

// viaJSON returns a Go value with no Python type as the value json.loads reads from its encoding/json text.
func viaJSON(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, &failure{kind: ErrType, text: "The value has no JSON form.", cause: err}
	}
	return DecodeLoose(data)
}

// raw returns the bytes in v and reports whether v is a byte slice or a byte array.
func raw(v any) ([]byte, bool) {
	r := reflect.ValueOf(v)
	if r.Kind() != reflect.Slice && r.Kind() != reflect.Array || r.Type().Elem().Kind() != reflect.Uint8 {
		return nil, false
	}
	out := make([]byte, r.Len())
	for i := range out {
		out[i] = byte(r.Index(i).Uint())
	}
	return out, true
}

// intRepr writes a bool or an int in decimal, and fails with ErrValue past 4300 digits like Python.
func intRepr(p pyValue) (string, error) {
	if p.large == nil {
		return strconv.FormatInt(p.whole, 10), nil
	}
	text := p.large.String()
	if digits := len(strings.TrimPrefix(text, "-")); digits > maxDigits {
		return "", tooLong(digits)
	}
	return text, nil
}

// floatJSON writes f the way json.dumps writes a float: NaN, Infinity and -Infinity, and the Python repr for a finite value.
func floatJSON(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return floatRepr(f)
}

// floatRepr writes f the way Python's repr writes a float: with the minimal digits that read back to f, in fixed notation with at
// least one fraction digit from 1e-4 up to below 1e16, and in exponent notation with a sign and at least two exponent digits outside
// that range. NaN and the infinities come out as nan, inf and -inf.
func floatRepr(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	text := strconv.FormatFloat(f, 'e', -1, 64)
	exp, _ := strconv.Atoi(text[strings.LastIndexByte(text, 'e')+1:])
	if exp < -4 || exp >= 16 {
		return text
	}
	text = strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(text, ".") {
		text += ".0"
	}
	return text
}

// PyInt converts v the way Python's int() converts a value json.loads returns. A bool gives 0 or 1, and a float gives its value cut
// toward zero. Text gives the decimal int it spells out, with spaces allowed at both ends, an optional sign, single underscores between
// digits and any Unicode decimal digits. A NaN and text that is not an int fail with ErrValue, an infinity fails with ErrOverflow, and
// None, a list or an object fails with ErrType. Text with more than 4300 digits fails with ErrValue, like Python.
func PyInt(v any) (*big.Int, error) {
	p := classify(v)
	switch p.kind {
	case KindBool, KindInt:
		return new(big.Int).Set(p.exact()), nil
	case KindFloat:
		switch {
		case math.IsNaN(p.float):
			return nil, &failure{kind: ErrValue, text: "NaN has no integer value."}
		case math.IsInf(p.float, 0):
			return nil, &failure{kind: ErrOverflow, text: "An infinity has no integer value."}
		}
		n, _ := new(big.Float).SetFloat64(math.Trunc(p.float)).Int(nil)
		return n, nil
	case KindStr:
		return intText(p.text)
	}
	return nil, &failure{kind: ErrType, text: "Only a number or text converts to an integer."}
}

// intText reads text the way int() reads a str in base 10.
func intText(s string) (*big.Int, error) {
	t, ok := numeral(s)
	sign := ""
	if ok && t != "" && (t[0] == '+' || t[0] == '-') {
		sign, t = t[:1], t[1:]
	}
	if ok {
		t, ok = unscored(t)
	}
	if !ok || t == "" || strings.ContainsFunc(t, func(r rune) bool { return r < '0' || r > '9' }) {
		return nil, &failure{kind: ErrValue, text: "The text is not an integer."}
	}
	if len(t) > maxDigits {
		return nil, tooLong(len(t))
	}
	n, _ := new(big.Int).SetString(sign+t, 10)
	return n, nil
}

// PyFloat converts v the way Python's float() converts a value json.loads returns. A bool gives 0 or 1, and an int gives its nearest
// float, with a tie going to the even float. Text gives the decimal number it spells out, with spaces allowed at both ends, an
// optional sign, single underscores between digits and any Unicode decimal digits, or inf, infinity or nan in any letter case with an
// optional sign. A number in text past the float range gives an infinity. An int past the float range fails with ErrOverflow, text
// that is not a number fails with ErrValue, and None, a list or an object fails with ErrType.
func PyFloat(v any) (float64, error) {
	p := classify(v)
	switch p.kind {
	case KindFloat:
		return p.float, nil
	case KindBool, KindInt:
		if p.large == nil {
			return float64(p.whole), nil
		}
		f, _ := new(big.Float).SetInt(p.large).Float64()
		if math.IsInf(f, 0) {
			return 0, &failure{kind: ErrOverflow, text: "The integer is too large for a float."}
		}
		return f, nil
	case KindStr:
		return floatText(p.text)
	}
	return 0, &failure{kind: ErrType, text: "Only a number or text converts to a float."}
}

// floatText reads text the way float() reads a str.
func floatText(s string) (float64, error) {
	t, ok := numeral(s)
	if ok {
		body := t
		if body != "" && (body[0] == '+' || body[0] == '-') {
			body = body[1:]
		}
		switch strings.ToLower(body) {
		case "inf", "infinity":
			if t[0] == '-' {
				return math.Inf(-1), nil
			}
			return math.Inf(1), nil
		case "nan":
			return math.NaN(), nil
		}
		t, ok = unscored(t)
	}
	if !ok || !decimalText(t) {
		return 0, &failure{kind: ErrValue, text: "The text is not a number."}
	}
	// A number past the float range gives an infinity, like Python
	f, _ := strconv.ParseFloat(t, 64)
	return f, nil
}

// decimalText reports whether t is a decimal number float() reads: an optional sign, digits with an optional point, at least one
// digit, and an optional exponent with an optional sign and at least one digit.
func decimalText(t string) bool {
	i := 0
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		i++
	}
	start := i
	i = digitsEnd(t, i)
	if i < len(t) && t[i] == '.' {
		i = digitsEnd(t, i+1)
	}
	if i == start || i == start+1 && t[start] == '.' {
		return false
	}
	if i < len(t) && (t[i] == 'e' || t[i] == 'E') {
		i++
		if i < len(t) && (t[i] == '+' || t[i] == '-') {
			i++
		}
		exponent := i
		i = digitsEnd(t, i)
		if i == exponent {
			return false
		}
	}
	return i == len(t)
}

// numeral returns s the way int() and float() see it before they parse. Each Unicode decimal digit becomes its ASCII digit, each
// Unicode space past ASCII becomes a space, and numeral then cuts the ASCII spaces at both ends. The second result is false when s has
// any other character past ASCII or a byte that is not UTF-8.
func numeral(s string) (string, bool) {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x7f:
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		default:
			n, ok := decimal(r)
			if !ok {
				return "", false
			}
			b.WriteByte(byte('0' + n))
		}
	}
	return strings.Trim(b.String(), " \t\n\v\f\r"), true
}

// decimal returns the value for a Unicode decimal digit. Unicode places each set of ten decimal digits in a run from zero to nine.
func decimal(r rune) (int, bool) {
	for _, g := range unicode.Nd.R16 {
		if lo, hi, step := rune(g.Lo), rune(g.Hi), rune(g.Stride); r >= lo && r <= hi && (r-lo)%step == 0 {
			return int((r-lo)/step) % 10, true
		}
	}
	for _, g := range unicode.Nd.R32 {
		if lo, hi, step := rune(g.Lo), rune(g.Hi), rune(g.Stride); r >= lo && r <= hi && (r-lo)%step == 0 {
			return int((r-lo)/step) % 10, true
		}
	}
	return 0, false
}

// unscored returns s without its underscores, and false unless each underscore sits between two digits.
func unscored(s string) (string, bool) {
	if !strings.Contains(s, "_") {
		return s, true
	}
	var b strings.Builder
	prev := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' {
			if !isDigit(prev) {
				return "", false
			}
		} else {
			if prev == '_' && !isDigit(c) {
				return "", false
			}
			b.WriteByte(c)
		}
		prev = c
	}
	if prev == '_' {
		return "", false
	}
	return b.String(), true
}

// PyStr converts v the way Python's str() converts a value json.loads returns. Text comes back unchanged and any other value as its
// Python repr: None, True and False, an int in decimal, a float in repr digits, text in quotes, and lists and objects in brackets and
// braces. A Go value with no Python type goes through encoding/json first, and bytes come back in the b'...' form. An int with more
// than 4300 digits fails with ErrValue, and lists and objects nested more than 10000 levels deep fail with ErrDepth.
func PyStr(v any) (string, error) {
	p := classify(v)
	if p.kind == KindStr {
		return p.text, nil
	}
	var b strings.Builder
	if err := pyRepr(&b, v, 0); err != nil {
		return "", err
	}
	return b.String(), nil
}

// PyStrip returns s without the whitespace that Python's str.strip() cuts at both ends: every Unicode space, and the separators
// U+001C to U+001F.
func PyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f })
}

// pyRepr writes v the way Python's repr writes it, nested depth levels deep.
func pyRepr(b *strings.Builder, v any, depth int) error {
	if depth > maxDepth {
		return ErrDepth
	}
	p := classify(v)
	switch p.kind {
	case KindNone:
		b.WriteString("None")
	case KindBool:
		if p.whole != 0 {
			b.WriteString("True")
		} else {
			b.WriteString("False")
		}
	case KindInt:
		text, err := intRepr(p)
		if err != nil {
			return err
		}
		b.WriteString(text)
	case KindFloat:
		b.WriteString(floatRepr(p.float))
	case KindStr:
		pyQuote(b, p.text)
	case KindList:
		b.WriteByte('[')
		for i, item := range items(p.inner) {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := pyRepr(b, item, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case KindDict:
		keys, get := entries(p.inner)
		b.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				b.WriteString(", ")
			}
			pyQuote(b, key)
			b.WriteString(": ")
			value, _ := get(key)
			if err := pyRepr(b, value, depth+1); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		if _, ok := v.(json.Marshaler); !ok {
			if data, ok := raw(p.inner); ok {
				bytesRepr(b, data)
				return nil
			}
		}
		plain, err := viaJSON(v)
		if err != nil {
			return err
		}
		return pyRepr(b, plain, depth+1)
	}
	return nil
}

// pyQuote writes s the way Python's repr quotes a str: in single quotes unless s has a single quote and no double quote, with the
// quote, the backslash, tab, newline and return escaped, and with every character Python does not print as a \x, \u or \U escape.
func pyQuote(b *strings.Builder, s string) {
	quote := rune('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	b.WriteRune(quote)
	for i := 0; i < len(s); {
		r, n := pyRune(s[i:])
		i += n
		switch {
		case r == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < ' ' || r == 0x7f:
			hexEscape(b, `\x`, r, 2)
		case r < 0x7f || unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			hexEscape(b, `\x`, r, 2)
		case r <= 0xffff:
			hexEscape(b, `\u`, r, 4)
		default:
			hexEscape(b, `\U`, r, 8)
		}
	}
	b.WriteRune(quote)
}

// bytesRepr writes data the way Python's repr writes bytes: b and a quote, the quote and the backslash escaped, tab, newline and
// return escaped, and every byte outside printable ASCII as a \x escape.
func bytesRepr(b *strings.Builder, data []byte) {
	quote := byte('\'')
	if slices.Contains(data, '\'') && !slices.Contains(data, '"') {
		quote = '"'
	}
	b.WriteByte('b')
	b.WriteByte(quote)
	for _, c := range data {
		switch {
		case c == quote || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c < ' ' || c >= 0x7f:
			hexEscape(b, `\x`, rune(c), 2)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte(quote)
}

// hexEscape writes prefix and then r in the given count of lowercase hex digits.
func hexEscape(b *strings.Builder, prefix string, r rune, digits int) {
	b.WriteString(prefix)
	for shift := (digits - 1) * 4; shift >= 0; shift -= 4 {
		b.WriteByte(hex[r>>shift&0xf])
	}
}
