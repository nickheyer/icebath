package safetext

import (
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// tags matches valid emoji tag sequences in group 1 or standalone Unicode TAG characters, compiled on first use.
var tags = lazyRegexp(`(\x{1F3F4}[\x{E0020}-\x{E007E}]{2,6}\x{E007F})|[\x{E0000}-\x{E007F}]`)

// bidis matches bidirectional embedding, override (U+202A-U+202E), and isolate (U+2066-U+2069) controls while preserving ZWJ and ZWNJ.
// It is compiled on first use.
var bidis = lazyRegexp(`[\x{202A}-\x{202E}\x{2066}-\x{2069}]`)

// objectType is *jsonx.Object, the single pointer type traversed by StripTagsDeep, read on first use.
var objectType = sync.OnceValue(reflect.TypeFor[*jsonx.Object])

// StripTags removes hidden Unicode TAG characters (U+E0000-U+E007F) while preserving valid emoji flag tag sequences.
// Clean input is returned without allocation.
func StripTags(text string) string {
	if !strings.ContainsFunc(text, tag) {
		return text
	}
	return tags().ReplaceAllString(text, "${1}")
}

// tag reports whether r is in the Unicode TAG block.
func tag(r rune) bool {
	return r >= 0xE0000 && r <= 0xE007F
}

// StripToolMetadata removes TAG characters and bidirectional embedding/override/isolate controls from MCP metadata.
func StripToolMetadata(text string) string {
	text = StripTags(text)
	if !bidis().MatchString(text) {
		return text
	}
	return bidis().ReplaceAllLiteralString(text, "")
}

// StripTagsDeep returns a deep copy of v with StripTags applied to all strings and map keys across strings, maps, slices, arrays, and *jsonx.Object.
// Other types are returned unchanged; cyclic or shared containers preserve graph structure, and colliding keys resolve deterministically.
func StripTagsDeep(v any) any {
	w := walk{done: map[visit]reflect.Value{}}
	return w.strip(v)
}

// visit uniquely identifies a visited container by address, type, and slice length.
type visit struct {
	at   uintptr
	typ  reflect.Type
	size int
}

// walk tracks visited containers during a StripTagsDeep call.
type walk struct {
	done map[visit]reflect.Value
}

// strip returns the stripped copy of v, or nil.
func (w *walk) strip(v any) any {
	if v == nil {
		return nil
	}
	return w.value(reflect.ValueOf(v)).Interface()
}

// value recursively strips supported containers while preserving Go types.
func (w *walk) value(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(StripTags(v.String())).Convert(v.Type())
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		return w.value(v.Elem())
	case reflect.Pointer:
		if v.IsNil() || v.Type() != objectType() {
			return v
		}
		return w.object(v)
	case reflect.Slice:
		if v.IsNil() || v.Type().Elem().Kind() == reflect.Uint8 {
			return v
		}
		seen := visit{at: v.Pointer(), typ: v.Type(), size: v.Len()}
		if out, ok := w.done[seen]; ok {
			return out
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		w.done[seen] = out
		for i := range v.Len() {
			out.Index(i).Set(w.value(v.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := range v.Len() {
			out.Index(i).Set(w.value(v.Index(i)))
		}
		return out
	case reflect.Map:
		return w.mapped(v)
	}
	return v
}

// mapped copies a map in deterministic sorted key order so colliding stripped keys resolve consistently.
func (w *walk) mapped(v reflect.Value) reflect.Value {
	if v.IsNil() {
		return v
	}
	seen := visit{at: v.Pointer(), typ: v.Type()}
	if out, ok := w.done[seen]; ok {
		return out
	}
	out := reflect.MakeMapWithSize(v.Type(), v.Len())
	w.done[seen] = out
	keys := v.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int {
		as, aok := keyed(a)
		bs, bok := keyed(b)
		switch {
		case aok && bok:
			return strings.Compare(as.String(), bs.String())
		case aok:
			return -1
		case bok:
			return 1
		}
		return 0
	})
	for _, key := range keys {
		value := w.value(v.MapIndex(key))
		if name, ok := keyed(key); ok {
			key = reflect.ValueOf(StripTags(name.String())).Convert(name.Type())
		}
		out.SetMapIndex(key, value)
	}
	return out
}

// object copies a *jsonx.Object while preserving insertion order on colliding keys.
func (w *walk) object(v reflect.Value) reflect.Value {
	seen := visit{at: v.Pointer(), typ: v.Type()}
	if out, ok := w.done[seen]; ok {
		return out
	}
	in := v.Interface().(*jsonx.Object)
	copied := jsonx.NewObject()
	out := reflect.ValueOf(copied)
	w.done[seen] = out
	for _, key := range in.Keys() {
		copied.Set(StripTags(key), w.strip(in.Value(key)))
	}
	return out
}

// keyed extracts a string value from a map key or string-backed interface.
func keyed(key reflect.Value) (reflect.Value, bool) {
	if key.Kind() == reflect.Interface {
		key = key.Elem()
	}
	return key, key.Kind() == reflect.String
}
