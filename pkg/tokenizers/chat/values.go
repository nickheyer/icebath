package chat

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// A list, shared by every name it is bound to so appending through one is seen through all, as Python's lists are
type List struct {
	Items []any
	// Written with parentheses, as a tuple
	Tuple bool
}

// A mapping in the order its keys were put in, as Python's dicts are
type Dict struct {
	keys   []any
	values map[any]any
}

func NewDict() *Dict { return &Dict{values: map[any]any{}} }

// The key as a dict holds it: whole numbers as int64, so 1 and 1.0 are one key
func dictKey(k any) any {
	switch v := k.(type) {
	case int:
		return int64(v)
	case float64:
		if v == math.Trunc(v) {
			return int64(v)
		}
	}
	return k
}

func (d *Dict) Get(k any) (any, bool) {
	v, ok := d.values[dictKey(k)]
	return v, ok
}

func (d *Dict) Set(k, v any) {
	k = dictKey(k)
	if _, ok := d.values[k]; !ok {
		d.keys = append(d.keys, k)
	}
	d.values[k] = v
}

func (d *Dict) Delete(k any) (any, bool) {
	k = dictKey(k)
	v, ok := d.values[k]
	if ok {
		delete(d.values, k)
		d.keys = slices.DeleteFunc(d.keys, func(have any) bool { return have == k })
	}
	return v, ok
}

func (d *Dict) Keys() []any { return slices.Clone(d.keys) }

func (d *Dict) Len() int { return len(d.keys) }

// A namespace() object, whose attributes a set statement may change from inside a loop
type Namespace struct{ *Dict }

// A name nothing defines, which prints as nothing and is false
type Undefined struct{ Name string }

// Something a template calls: a global, a macro or a bound method
type Callable func(c *call) (any, error)

// The arguments of a call, positional and by name
type call struct {
	args   []any
	kwargs *Dict
	r      *renderer
	caller any
}

// The value of a Go value of JSON's kinds: maps and slices as dicts and lists, numbers as int64 or float64
func FromGo(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int64, float64, *List, *Dict, *Namespace, Undefined, Callable:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case float32:
		return float64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	case []any:
		out := &List{Items: make([]any, len(x))}
		for i, item := range x {
			out.Items[i] = FromGo(item)
		}
		return out
	case []string:
		out := &List{Items: make([]any, len(x))}
		for i, item := range x {
			out.Items[i] = item
		}
		return out
	case []map[string]any:
		out := &List{Items: make([]any, len(x))}
		for i, item := range x {
			out.Items[i] = FromGo(item)
		}
		return out
	case map[string]any:
		d := NewDict()
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range x {
				if !yield(k) {
					return
				}
			}
		}) {
			d.Set(k, FromGo(x[k]))
		}
		return d
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	var decoded any
	if json.Unmarshal(data, &decoded) != nil {
		return string(data)
	}
	return FromGo(decoded)
}

// Python's truth of a value
func truthy(v any) bool {
	switch x := v.(type) {
	case nil, Undefined:
		return false
	case bool:
		return x
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case *List:
		return len(x.Items) > 0
	case *Dict:
		return x.Len() > 0
	}
	return true
}

// A float as Python writes it: the shortest digits that read back the same, an exponent past 1e16 or below 1e-4, a .0 on whole numbers
func pyFloat(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(e, "e")
	x, _ := strconv.Atoi(exp)
	if x < -4 || x >= 16 {
		sign := "+"
		if x < 0 {
			sign, x = "-", -x
		}
		return mantissa + "e" + sign + fmt.Sprintf("%02d", x)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}
	return s
}

// A string as Python's repr writes it
func pyRepr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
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
		case r < 0x20 || r == 0x7F:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// A value as Python's str writes it, which is what {{ }} prints
func toString(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case Undefined:
		return ""
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyFloat(x)
	case string:
		return x
	}
	return repr(v)
}

// A value as Python's repr writes it, which is how lists and dicts print what they hold
func repr(v any) string {
	switch x := v.(type) {
	case string:
		return pyRepr(x)
	case *List:
		parts := make([]string, len(x.Items))
		for i, item := range x.Items {
			parts[i] = repr(item)
		}
		if x.Tuple {
			if len(parts) == 1 {
				return "(" + parts[0] + ",)"
			}
			return "(" + strings.Join(parts, ", ") + ")"
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *Dict:
		parts := make([]string, 0, x.Len())
		for _, k := range x.keys {
			parts = append(parts, repr(k)+": "+repr(x.values[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *Namespace:
		return "<Namespace " + repr(x.Dict) + ">"
	case Callable:
		return "<function>"
	}
	return toString(v)
}

// A value as Python's json.dumps writes it, with indent and separators as asked and non-ASCII kept, the way transformers' chat templates
// call tojson
func toJSON(v any, indent string, item, key string, sortKeys bool, depth int) string {
	switch x := v.(type) {
	case nil, Undefined:
		return "null"
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			return map[bool]string{true: "Infinity", false: "-Infinity"}[x > 0]
		}
		return pyFloat(x)
	case string:
		return jsonString(x)
	case *List:
		if len(x.Items) == 0 {
			return "[]"
		}
		parts := make([]string, len(x.Items))
		for i, it := range x.Items {
			parts[i] = toJSON(it, indent, item, key, sortKeys, depth+1)
		}
		return wrapJSON("[", "]", parts, indent, item, depth)
	case *Namespace:
		return toJSON(x.Dict, indent, item, key, sortKeys, depth)
	case *Dict:
		if x.Len() == 0 {
			return "{}"
		}
		keys := x.Keys()
		if sortKeys {
			slices.SortFunc(keys, func(a, b any) int { return strings.Compare(toString(a), toString(b)) })
		}
		parts := make([]string, len(keys))
		for i, k := range keys {
			name := toString(k)
			if b, ok := k.(bool); ok {
				name = map[bool]string{true: "true", false: "false"}[b]
			} else if k == nil {
				name = "null"
			}
			parts[i] = jsonString(name) + key + toJSON(x.values[k], indent, item, key, sortKeys, depth+1)
		}
		return wrapJSON("{", "}", parts, indent, item, depth)
	}
	return jsonString(toString(v))
}

func wrapJSON(open, shut string, parts []string, indent, item string, depth int) string {
	if indent == "" && !strings.HasPrefix(item, "\n") {
		return open + strings.Join(parts, item) + shut
	}
	inner := "\n" + strings.Repeat(indent, depth+1)
	return open + inner + strings.Join(parts, strings.TrimRight(item, " ")+inner) + "\n" + strings.Repeat(indent, depth) + shut
}

// A string as JSON writes it with non-ASCII characters kept as they are
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// The kind of a value as an error names it
func kind(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case Undefined:
		return "Undefined"
	case bool:
		return "bool"
	case int64:
		return "int"
	case float64:
		return "float"
	case string:
		return "str"
	case *List:
		return "list"
	case *Dict:
		return "dict"
	case *Namespace:
		return "Namespace"
	case Callable:
		return "function"
	}
	return fmt.Sprintf("%T", v)
}
