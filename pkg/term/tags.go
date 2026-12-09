package term

import (
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// tags matches a valid emoji tag sequence in its first group, which is a black flag, two to six tag spec characters and the cancel
// tag, or else any single character in the Unicode TAG block
var tags = regexp.MustCompile(`(\x{1F3F4}[\x{E0020}-\x{E007E}]{2,6}\x{E007F})|[\x{E0000}-\x{E007F}]`)

// bidis matches a bidirectional embedding or override control (U+202A to U+202E) or isolate control (U+2066 to U+2069). These change
// the order text renders in, so a tool description can read one way to the user and another way to the model. ZWJ and ZWNJ are not in
// the set because emoji and several scripts need them.
var bidis = regexp.MustCompile(`[\x{202A}-\x{202E}\x{2066}-\x{2069}]`)

// objectType is the ordered JSON object pointer, the one pointer type StripTagsDeep walks into
var objectType = reflect.TypeFor[*jsonx.Object]()

// StripTags returns text without its Unicode TAG characters (U+E0000 to U+E007F). A terminal or chat app shows them as nothing, but a
// model's tokenizer still reads them, so untrusted tool output can smuggle hidden instructions in them. A valid emoji tag sequence, the
// Scottish flag for example, stays whole, and a black flag with tag characters but no cancel tag keeps the flag and loses the tags.
// Text with no TAG character returns unchanged.
func StripTags(text string) string {
	if !strings.ContainsFunc(text, tag) {
		return text
	}
	return tags.ReplaceAllString(text, "${1}")
}

// tag reports whether r is in the Unicode TAG block
func tag(r rune) bool {
	return r >= 0xE0000 && r <= 0xE007F
}

// StripToolMetadata returns text after StripTags with its bidirectional embedding, override and isolate controls removed too. MCP tool
// names, descriptions and schema text go through it.
func StripToolMetadata(text string) string {
	text = StripTags(text)
	if !bidis.MatchString(text) {
		return text
	}
	return bidis.ReplaceAllLiteralString(text, "")
}

// StripTagsDeep returns a copy of v with StripTags applied to every string in it, map keys included, for JSON values a server sends
// with strings nested at any depth. It walks strings, maps, slices, arrays and *jsonx.Object values, and returns every other value
// (a number, a bool, a struct, any other pointer, a byte slice) unchanged. A copy keeps the Go type of its source, and a nil map or
// slice stays nil. When two keys strip to the same key, the later key's value wins: later in key order for a *jsonx.Object, which also
// keeps the first key's place, and later in sorted key order for a map, because a Go map has no key order. A map, slice or object
// reached twice is copied once, so a cycle in v is the same cycle in the copy.
func StripTagsDeep(v any) any {
	w := walk{done: map[visit]reflect.Value{}}
	return w.strip(v)
}

// visit identifies a map, slice or object the walk has started to copy: its address, its type and, for a slice, its length
type visit struct {
	at   uintptr
	typ  reflect.Type
	size int
}

// walk is one StripTagsDeep call, with the copy made for each container it has reached
type walk struct {
	done map[visit]reflect.Value
}

// strip returns the stripped copy of v, and nil for nil
func (w *walk) strip(v any) any {
	if v == nil {
		return nil
	}
	return w.value(reflect.ValueOf(v)).Interface()
}

// value returns the stripped copy of v with the type of v, or v itself when v is a kind StripTagsDeep does not walk into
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
		if v.IsNil() || v.Type() != objectType {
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

// mapped returns the stripped copy of the map in v. Keys are visited in sorted order with the string keys first, so when two string
// keys strip to the same key the value of the one that sorts later wins on every run.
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

// object returns the stripped copy of the *jsonx.Object in v. Setting a stripped key a second time replaces its value and keeps its
// first place, the same order a Python dict keeps.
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

// keyed reports whether a map key is a string or an interface that holds a string, and returns that string value
func keyed(key reflect.Value) (reflect.Value, bool) {
	if key.Kind() == reflect.Interface {
		key = key.Elem()
	}
	return key, key.Kind() == reflect.String
}
