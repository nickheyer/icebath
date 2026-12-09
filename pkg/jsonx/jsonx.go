// Package jsonx reads and writes JSON as Python's json module does, which the files training and evaluation tools read are written in:
// an object keeps the order of its keys, a number the text it was written with, and a value is laid out as json.dumps lays it out, with a
// space after each comma and colon and the text of strings left as it is
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Object of JSON whose keys keep the order they were set in, the first setting of a key giving its place
type Object struct {
	keys   []string
	values map[string]any
}

// Object of the keys and values given in turn, each key a string
func NewObject(pairs ...any) *Object {
	o := &Object{values: map[string]any{}}
	for i := 0; i+1 < len(pairs); i += 2 {
		key, _ := pairs[i].(string)
		o.Set(key, pairs[i+1])
	}
	return o
}

// Sets the key to the value, the key kept in its place when it was set before and put last when it is new
func (o *Object) Set(key string, value any) {
	if o.values == nil {
		o.values = map[string]any{}
	}
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

// Value of the key, and whether the object has it
func (o *Object) Get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	value, ok := o.values[key]
	return value, ok
}

// Value of the key, nil when the object has none
func (o *Object) Value(key string) any {
	value, _ := o.Get(key)
	return value
}

// Removes the key and its value
func (o *Object) Delete(key string) {
	if o == nil {
		return
	}
	if _, ok := o.values[key]; !ok {
		return
	}
	delete(o.values, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

// Keys in their order
func (o *Object) Keys() []string {
	if o == nil {
		return nil
	}
	return slices.Clone(o.keys)
}

func (o *Object) Len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

// Copy of the object holding the same values in the same order
func (o *Object) Clone() *Object {
	out := NewObject()
	for _, key := range o.Keys() {
		out.Set(key, o.values[key])
	}
	return out
}

// The object as one line of JSON in its order, for code that writes it through encoding/json. encoding/json takes only valid JSON from
// it, so a float that is no finite number comes out as null
func (o *Object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	if err := (&writer{b: &b, finite: true}).value(o); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Value of the JSON text: an *Object, a []any, a string, a json.Number, a bool or nil, objects keeping the order of their keys
func Decode(data []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := decoded(d)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, &json.SyntaxError{Offset: d.InputOffset()}
	}
	return v, nil
}

// Next value of the decoder, objects and arrays whole
func decoded(d *json.Decoder) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delim {
	case '{':
		o := NewObject()
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			name, _ := key.(string)
			value, err := decoded(d)
			if err != nil {
				return nil, err
			}
			o.Set(name, value)
		}
		if _, err := d.Token(); err != nil {
			return nil, err
		}
		return o, nil
	case '[':
		list := []any{}
		for d.More() {
			value, err := decoded(d)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		if _, err := d.Token(); err != nil {
			return nil, err
		}
		return list, nil
	}
	return nil, &json.SyntaxError{Offset: d.InputOffset()}
}

// One line of JSON as json.dumps writes it with ensure_ascii off: a space after each comma and colon, text left as it is
func Encode(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := (&writer{b: &b}).value(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// JSON as json.dump writes it with an indent of two: each item on its own line, every character past ASCII escaped when ascii is set
func Indent(v any, ascii bool) ([]byte, error) {
	var b bytes.Buffer
	if err := (&writer{b: &b, indent: "  ", ascii: ascii}).value(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

type writer struct {
	b      *bytes.Buffer
	indent string
	ascii  bool
	depth  int
	// finite writes null for NaN and the infinities, which json.dumps writes as NaN, Infinity and -Infinity
	finite bool
}

// Writes what comes before the item at the place: its comma, and its line and indent when indenting
func (w *writer) item(place int) {
	if place > 0 {
		w.b.WriteByte(',')
		if w.indent == "" {
			w.b.WriteByte(' ')
		}
	}
	w.line()
}

func (w *writer) line() {
	if w.indent == "" {
		return
	}
	w.b.WriteByte('\n')
	for range w.depth {
		w.b.WriteString(w.indent)
	}
}

func (w *writer) value(v any) error {
	switch x := v.(type) {
	case nil:
		w.b.WriteString("null")
	case bool:
		w.b.WriteString(strconv.FormatBool(x))
	case string:
		w.text(x)
	case json.Number:
		if _, err := strconv.ParseFloat(string(x), 64); err != nil {
			return errors.New("jsonx: " + strconv.Quote(string(x)) + " is not a number")
		}
		w.b.WriteString(string(x))
	case int:
		w.b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		w.b.WriteString(strconv.FormatInt(x, 10))
	case int32:
		w.b.WriteString(strconv.FormatInt(int64(x), 10))
	case uint64:
		w.b.WriteString(strconv.FormatUint(x, 10))
	case uint32:
		w.b.WriteString(strconv.FormatUint(uint64(x), 10))
	case float64:
		w.float(x)
	case float32:
		w.float(float64(x))
	case *Object:
		if x == nil {
			w.b.WriteString("null")
			return nil
		}
		return w.object(x.keys, func(key string) any { return x.values[key] })
	case map[string]any:
		keys := make([]string, 0, len(x))
		for key := range x {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return w.object(keys, func(key string) any { return x[key] })
	case []any:
		return w.list(len(x), func(i int) any { return x[i] })
	case []string:
		return w.list(len(x), func(i int) any { return x[i] })
	case []*Object:
		return w.list(len(x), func(i int) any { return x[i] })
	case []map[string]any:
		return w.list(len(x), func(i int) any { return x[i] })
	default:
		// Anything else goes through encoding/json, its text then laid out as the rest
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		decoded, err := Decode(data)
		if err != nil {
			return err
		}
		return w.value(decoded)
	}
	return nil
}

func (w *writer) object(keys []string, value func(key string) any) error {
	if len(keys) == 0 {
		w.b.WriteString("{}")
		return nil
	}
	w.b.WriteByte('{')
	w.depth++
	for i, key := range keys {
		w.item(i)
		w.text(key)
		w.b.WriteString(": ")
		if err := w.value(value(key)); err != nil {
			return err
		}
	}
	w.depth--
	w.line()
	w.b.WriteByte('}')
	return nil
}

func (w *writer) list(n int, at func(i int) any) error {
	if n == 0 {
		w.b.WriteString("[]")
		return nil
	}
	w.b.WriteByte('[')
	w.depth++
	for i := range n {
		w.item(i)
		if err := w.value(at(i)); err != nil {
			return err
		}
	}
	w.depth--
	w.line()
	w.b.WriteByte(']')
	return nil
}

// Writes a float the way json.dumps writes it, through floatJSON: the Python repr, which keeps .0 on an integral value and switches to an
// exponent of at least two digits below 1e-4 and from 1e16 up, and NaN, Infinity and -Infinity for what is no finite number. A float32
// is the Python float of the same value, as Dumps writes it. With finite set, what is no finite number is null
func (w *writer) float(f float64) {
	if w.finite && (math.IsNaN(f) || math.IsInf(f, 0)) {
		w.b.WriteString("null")
		return
	}
	w.b.WriteString(floatJSON(f))
}

const hex = "0123456789abcdef"

// Writes the text quoted: quotes, backslashes and control characters escaped, a character that is not UTF-8 as U+FFFD, and with ascii every
// character past ASCII as \u escapes
func (w *writer) text(s string) {
	w.b.WriteByte('"')
	for _, r := range strings.ToValidUTF8(s, "�") {
		switch {
		case r == '"':
			w.b.WriteString(`\"`)
		case r == '\\':
			w.b.WriteString(`\\`)
		case r == '\n':
			w.b.WriteString(`\n`)
		case r == '\r':
			w.b.WriteString(`\r`)
		case r == '\t':
			w.b.WriteString(`\t`)
		case r == '\b':
			w.b.WriteString(`\b`)
		case r == '\f':
			w.b.WriteString(`\f`)
		case r < 0x20 || w.ascii && r == 0x7f:
			w.escape(r)
		case w.ascii && r > 0x7f:
			if r > 0xffff {
				r -= 0x10000
				w.escape(0xd800 + r>>10)
				w.escape(0xdc00 + r&0x3ff)
				continue
			}
			w.escape(r)
		default:
			w.b.WriteRune(r)
		}
	}
	w.b.WriteByte('"')
}

func (w *writer) escape(r rune) {
	w.b.WriteString(`\u`)
	w.b.WriteByte(hex[r>>12&0xf])
	w.b.WriteByte(hex[r>>8&0xf])
	w.b.WriteByte(hex[r>>4&0xf])
	w.b.WriteByte(hex[r&0xf])
}

// Whether a value counts as true as Python tests it: false for nil, false, zero, empty text and empty lists and objects
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case *Object:
		return x.Len() > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Number a value holds, false for a value that is none
func Float(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// Whole number a value holds, false for a value that is none or has a fraction
func Int(v any) (int64, bool) {
	f, ok := Float(v)
	if !ok || f != math.Trunc(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int64(f), true
}

// Text of a value as Python's str writes it of the values JSON holds: text as it is, anything else as its repr
func Text(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b strings.Builder
	repr(&b, v)
	return b.String()
}

// Writes a value as Python's repr writes it: None, True and False, numbers as written, text quoted, lists and objects with their items
func repr(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("None")
	case bool:
		if x {
			b.WriteString("True")
		} else {
			b.WriteString("False")
		}
	case string:
		quoted(b, x)
	case json.Number:
		b.WriteString(string(x))
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString(floatRepr(x))
	case float32:
		b.WriteString(floatRepr(float64(x)))
	case []any:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			repr(b, item)
		}
		b.WriteByte(']')
	case *Object:
		b.WriteByte('{')
		for i, key := range x.Keys() {
			if i > 0 {
				b.WriteString(", ")
			}
			quoted(b, key)
			b.WriteString(": ")
			repr(b, x.Value(key))
		}
		b.WriteByte('}')
	default:
		data, _ := Encode(x)
		b.Write(data)
	}
}

// Writes text as Python's repr quotes it: in single quotes unless it holds one and no double quote, the quote, backslashes and what does
// not print escaped
func quoted(b *strings.Builder, s string) {
	quote := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == ' ' || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			b.WriteString(`\x` + string(hex[r>>4]) + string(hex[r&0xf]))
		case r < 0x10000:
			b.WriteString(fmt.Sprintf(`\u%04x`, r))
		default:
			b.WriteString(fmt.Sprintf(`\U%08x`, r))
		}
	}
	b.WriteByte(quote)
}
