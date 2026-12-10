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
	// maxDigits is Python's default sys.int_info.default_max_str_digits limit.
	maxDigits = 4300
	// maxDepth is the maximum container nesting depth matching encoding/json and Decode.
	maxDepth = 10000
)

var (
	// ErrValue corresponds to Python ValueError (invalid JSON syntax, digit-limit overflow, invalid number strings, or lone surrogates).
	ErrValue = errors.New("invalid value for conversion")
	// ErrType corresponds to Python TypeError for unsupported value types.
	ErrType = errors.New("unsupported type for conversion")
	// ErrOverflow corresponds to Python OverflowError (infinity to int, or out-of-range int to float).
	ErrOverflow = errors.New("number out of range for conversion")
	// ErrDepth corresponds to Python RecursionError when nesting exceeds 10000 levels.
	ErrDepth = errors.New("nesting depth exceeds 10000 levels")
)

// failure wraps a sentinel error kind with a formatted message and optional underlying cause.
type failure struct {
	kind  error
	text  string
	cause error
}

func (f *failure) Error() string { return f.text }

// Unwrap returns the sentinel error kind and optional underlying cause.
func (f *failure) Unwrap() []error {
	if f.cause == nil {
		return []error{f.kind}
	}
	return []error{f.kind, f.cause}
}

// DecodeError reports invalid JSON encountered by DecodeLoose (corresponding to Python JSONDecodeError / ErrValue).
type DecodeError struct {
	Problem string // syntax error description at Offset
	Offset  int    // byte offset in the input
}

// Error returns the formatted decode error message.
func (e *DecodeError) Error() string {
	return "invalid JSON: " + e.Problem + " at byte " + strconv.Itoa(e.Offset)
}

// Unwrap returns ErrValue.
func (e *DecodeError) Unwrap() error { return ErrValue }

// Kind identifies the Python type corresponding to a Go value.
type Kind uint8

// KindOther covers Go values without a Python JSON type. Subsequent constants correspond to json.loads result types.
const (
	KindOther Kind = iota // Go value with no Python JSON type (bytes, struct, channel, or func)
	KindNone              // nil or typed nil pointer
	KindBool              // bool
	KindInt               // Go integer types, *big.Int, and integer json.Number
	KindFloat             // float32, float64, and non-integer json.Number
	KindStr               // string
	KindList              // slice or array of non-byte elements
	KindDict              // *Object or string-keyed map
)

// KindOf returns the Python type for v, unwrapping pointers, interfaces, and named types.
func KindOf(v any) Kind {
	return classify(v).kind
}

// pyValue normalizes a Go value into its Python representation.
type pyValue struct {
	kind  Kind
	whole int64    // bool (0 or 1) or int64 integer
	large *big.Int // integer outside int64 range
	float float64  // float value
	text  string   // string value
	inner any      // underlying list, dict, or unsupported value
}

// exact returns a bool or int as a *big.Int.
func (p pyValue) exact() *big.Int {
	if p.large != nil {
		return p.large
	}
	return big.NewInt(p.whole)
}

// numeric reports whether p is a bool, int, or float.
func (p pyValue) numeric() bool {
	return p.kind == KindBool || p.kind == KindInt || p.kind == KindFloat
}

// classify normalizes v into a pyValue, following pointers, interfaces, and named types.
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

// unsigned converts a uint64 to a pyValue integer.
func unsigned(u uint64) pyValue {
	if u <= math.MaxInt64 {
		return pyValue{kind: KindInt, whole: int64(u)}
	}
	return pyValue{kind: KindInt, large: new(big.Int).SetUint64(u)}
}

// number parses a json.Number as an int, float, or KindOther if invalid.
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

// items extracts the elements of a list value.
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

// entries extracts the ordered keys and lookup function for a dict value (sorting Go map keys).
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

// sorted returns map keys sorted by Python code point order.
func sorted[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	order(keys)
	return keys
}

// order sorts keys in Python code point order.
func order(keys []string) {
	slices.SortStableFunc(keys, func(a, b string) int { return strings.Compare(canonical(a), canonical(b)) })
}

// pyRune decodes the next UTF-8 rune, three-byte lone surrogate, or surrogateescape byte (U+DC00 + byte).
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

// appendCode appends r in UTF-8, preserving lone surrogates in their three-byte encoding.
func appendCode(b []byte, r rune) []byte {
	if r >= 0xd800 && r <= 0xdfff {
		return append(b, 0xed, byte(0x80|r>>6&0x3f), byte(0x80|r&0x3f))
	}
	return utf8.AppendRune(b, r)
}

// canonical normalizes invalid UTF-8 bytes in s to three-byte surrogateescape form so equal Python code points share the same bytes.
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

// DecodeLoose decodes JSON matching Python's json.loads, supporting NaN, Infinity, -Infinity, arbitrary-precision integers (up to 4300
// digits), and surrogate-escaped strings. Returns *DecodeError on syntax errors, ErrValue on digit-limit overflow, and ErrDepth when
// nesting exceeds 10000 levels.
func DecodeLoose(data []byte) (any, error) {
	d := &decoder{s: string(data)}
	if strings.HasPrefix(d.s, "\xef\xbb\xbf") {
		return nil, d.fail("unexpected byte order mark")
	}
	d.space()
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	d.space()
	if d.i < len(d.s) {
		return nil, d.fail("extra data after value")
	}
	return v, nil
}

// decoder parses JSON input.
type decoder struct {
	s string // JSON input
	i int    // current byte offset
}

// fail returns a *DecodeError for the syntax error at the current offset.
func (d *decoder) fail(problem string) error {
	return &DecodeError{Problem: problem, Offset: d.i}
}

// space skips JSON whitespace at the current offset.
func (d *decoder) space() {
	for d.i < len(d.s) && (d.s[d.i] == ' ' || d.s[d.i] == '\t' || d.s[d.i] == '\n' || d.s[d.i] == '\r') {
		d.i++
	}
}

// value parses the JSON value at the current offset.
func (d *decoder) value(depth int) (any, error) {
	rest := d.s[d.i:]
	switch {
	case rest == "":
		return nil, d.fail("expected value")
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
		return nil, d.fail("expected value")
	}
	text := d.s[d.i:end]
	if fraction {
		// Float literals exceeding float64 range produce +/-Infinity, matching Python float().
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

// text parses the remainder of a string literal after its opening quote.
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
			return "", d.fail("unescaped control character in string")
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
	return "", &DecodeError{Problem: "unterminated string", Offset: start}
}

// escape parses a backslash escape sequence, combining valid high/low surrogate pairs.
func (d *decoder) escape(start int) (rune, error) {
	at := d.i
	d.i++
	if d.i >= len(d.s) {
		return 0, &DecodeError{Problem: "unterminated string", Offset: start}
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
		return 0, d.fail("invalid escape sequence")
	}
	r, ok := hex4(d.s, d.i+1)
	if !ok {
		return 0, &DecodeError{Problem: `invalid \u escape`, Offset: at}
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

// hex4 parses four hexadecimal digits at offset i.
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

// object parses a JSON object starting at the opening brace.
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
			return nil, d.fail("expected quoted key")
		}
		d.i++
		key, err := d.text()
		if err != nil {
			return nil, err
		}
		d.space()
		if d.i >= len(d.s) || d.s[d.i] != ':' {
			return nil, d.fail("expected colon after key")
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

// list parses a JSON array starting at the opening bracket.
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

// next checks for the closing delimiter end or consumes a comma separator, rejecting trailing commas.
func (d *decoder) next(end byte) (bool, error) {
	d.space()
	if d.i < len(d.s) && d.s[d.i] == end {
		d.i++
		return true, nil
	}
	if d.i >= len(d.s) || d.s[d.i] != ',' {
		return false, d.fail("expected comma between items")
	}
	comma := d.i
	d.i++
	d.space()
	if d.i < len(d.s) && d.s[d.i] == end {
		return false, &DecodeError{Problem: "trailing comma", Offset: comma}
	}
	return false, nil
}

// literal scans a JSON number starting at i, returning its end offset, whether it has a fraction or exponent, and validity.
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

// digitsEnd advances past consecutive ASCII digits starting at i.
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

// intLiteral parses an integer literal as int64 or *big.Int.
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

// tooLong returns an ErrValue error when an integer exceeds 4300 digits.
func tooLong(digits int) error {
	return &failure{kind: ErrValue, text: "integer has " + strconv.Itoa(digits) + " digits, exceeding the 4300-digit limit"}
}

// Style configures formatting for Dumps. The zero Style matches json.dumps with no arguments.
type Style struct {
	Compact bool // use separators=(",", ":") instead of ", " and ": "
	Unicode bool // emit non-ASCII runes directly (ensure_ascii=False)
	Sorted  bool // sort object keys by code point (sort_keys=True)
}

// Dumps formats v matching Python's json.dumps with style. Returns ErrType for bytes or unsupported types, ErrValue when integers exceed
// 4300 digits, and ErrDepth when nesting exceeds 10000 levels.
func Dumps(v any, style Style) ([]byte, error) {
	d := &dumper{style: style}
	if err := d.value(v, 0); err != nil {
		return nil, err
	}
	return d.b, nil
}

// CompactSize returns the UTF-8 byte length of compact Unicode Dumps output, failing with ErrValue on lone surrogates.
func CompactSize(v any) (int, error) {
	data, err := Dumps(v, Style{Compact: true, Unicode: true})
	if err != nil {
		return 0, err
	}
	if !utf8.Valid(data) {
		return 0, &failure{kind: ErrValue, text: "text contains a lone surrogate that cannot be encoded as UTF-8"}
	}
	return len(data), nil
}

// dumper accumulates formatted JSON output for Dumps.
type dumper struct {
	b     []byte
	style Style
}

// value encodes v at nesting depth.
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

// text encodes s as a JSON string according to style.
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

// escape writes r as a lowercase four-digit \u escape.
func (d *dumper) escape(r rune) {
	d.b = append(d.b, '\\', 'u', hex[r>>12&0xf], hex[r>>8&0xf], hex[r>>4&0xf], hex[r&0xf])
}

// comma writes an element separator.
func (d *dumper) comma() {
	d.b = append(d.b, ',')
	if !d.style.Compact {
		d.b = append(d.b, ' ')
	}
}

// colon writes a key/value separator.
func (d *dumper) colon() {
	d.b = append(d.b, ':')
	if !d.style.Compact {
		d.b = append(d.b, ' ')
	}
}

// list encodes values as a JSON array at depth.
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

// dict encodes a dictionary value at depth.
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

// other encodes Go values without a Python type via encoding/json, rejecting byte slices and arrays.
func (d *dumper) other(v, inner any, depth int) error {
	if _, ok := v.(json.Marshaler); !ok {
		if _, ok := raw(inner); ok {
			return &failure{kind: ErrType, text: "bytes are not JSON serializable"}
		}
	}
	plain, err := viaJSON(v)
	if err != nil {
		return err
	}
	return d.value(plain, depth+1)
}

// viaJSON round-trips a Go value through encoding/json and DecodeLoose.
func viaJSON(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, &failure{kind: ErrType, text: "value is not JSON serializable", cause: err}
	}
	return DecodeLoose(data)
}

// raw returns the byte contents of a byte slice or byte array.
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

// intRepr formats a bool or int in decimal, enforcing the 4300-digit limit.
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

// floatJSON formats f for json.dumps (handling NaN and +/-Infinity).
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

// floatRepr formats f matching Python repr(), using fixed notation for [1e-4, 1e16) and exponent notation outside that range.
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

// PyInt converts v to *big.Int matching Python's int() on JSON-decoded values, returning ErrValue, ErrOverflow, or ErrType on invalid
// inputs.
func PyInt(v any) (*big.Int, error) {
	p := classify(v)
	switch p.kind {
	case KindBool, KindInt:
		return new(big.Int).Set(p.exact()), nil
	case KindFloat:
		switch {
		case math.IsNaN(p.float):
			return nil, &failure{kind: ErrValue, text: "cannot convert NaN to integer"}
		case math.IsInf(p.float, 0):
			return nil, &failure{kind: ErrOverflow, text: "cannot convert infinity to integer"}
		}
		n, _ := new(big.Float).SetFloat64(math.Trunc(p.float)).Int(nil)
		return n, nil
	case KindStr:
		return intText(p.text)
	}
	return nil, &failure{kind: ErrType, text: "int() argument must be a number or string"}
}

// intText parses a base-10 integer string using Python int() rules.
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
		return nil, &failure{kind: ErrValue, text: "invalid integer string"}
	}
	if len(t) > maxDigits {
		return nil, tooLong(len(t))
	}
	n, _ := new(big.Int).SetString(sign+t, 10)
	return n, nil
}

// PyFloat converts v to float64 matching Python's float() on JSON-decoded values.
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
			return 0, &failure{kind: ErrOverflow, text: "integer too large to convert to float"}
		}
		return f, nil
	case KindStr:
		return floatText(p.text)
	}
	return 0, &failure{kind: ErrType, text: "float() argument must be a number or string"}
}

// floatText parses a float string using Python float() rules.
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
		return 0, &failure{kind: ErrValue, text: "invalid float string"}
	}
	// Numbers exceeding float64 range evaluate to +/-Infinity, matching Python.
	f, _ := strconv.ParseFloat(t, 64)
	return f, nil
}

// decimalText reports whether t is a valid decimal float literal.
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

// numeral normalizes Unicode decimal digits and whitespace in s to ASCII before integer or float parsing.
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

// decimal returns the numeric value (0-9) of a Unicode decimal digit rune.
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

// unscored strips valid single underscores between digits in s.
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

// PyStr formats v matching Python's str() on JSON-decoded values.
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

// PyStrip trims leading and trailing whitespace matching Python's str.strip().
func PyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f })
}

// pyRepr formats v in Python repr() notation at depth.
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

// pyQuote formats s using Python str repr() quoting rules.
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

// bytesRepr formats data using Python bytes repr() (b'...') rules.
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

// hexEscape writes prefix followed by r in the specified number of lowercase hex digits.
func hexEscape(b *strings.Builder, prefix string, r rune, digits int) {
	b.WriteString(prefix)
	for shift := (digits - 1) * 4; shift >= 0; shift -= 4 {
		b.WriteByte(hex[r>>shift&0xf])
	}
}
