package credential

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// shownPaths is the maximum number of keys listed individually in a MaskError.
const shownPaths = 5

// identities lists map fields used to identify list items stably across reordering.
var identities = []string{"name", "id", "key"}

// Leaf represents a scalar credential entry inside a settings value.
type Leaf struct {
	// Path is the dot-joined key path, with literal dots escaped as \. and list items by index.
	Path string
	// Where is the stable location path, identifying list items by name, id, or key (e.g. [name=a]), or [*] when absent.
	Where []string
	// Value is the leaf credential value.
	Value any
}

// Leaves returns all credential leaves under prefix in doc, ordered deterministically with map keys sorted.
// secret determines whether a path is a credential. When nil, the last non-index segment is checked via Secret.
func Leaves(doc any, prefix []string, secret func(path []string) bool) []Leaf {
	if secret == nil {
		secret = named
	}
	path := slices.Clip(slices.Clone(prefix))
	var out []Leaf
	if !container(doc) {
		if len(path) > 0 && secret(slices.Clone(path)) {
			out = append(out, Leaf{Path: typed(path), Where: slices.Clone(path), Value: doc})
		}
		return out
	}
	walk(doc, path, slices.Clip(slices.Clone(path)), secret, &out)
	return out
}

// Refuse rejects a settings write if it replaces a credential with a masked copy, returning *MaskError or nil.
// Existing masks at the same stable location are preserved, and passwords only reject markers or masks of their stored value.
func Refuse(written any, held func() any, prefix []string, secret func(path []string) bool) error {
	var masked []Leaf
	for _, leaf := range Leaves(written, prefix, secret) {
		if Suspect(leaf.Path, leaf.Value) {
			masked = append(masked, leaf)
		}
	}
	if len(masked) == 0 {
		return nil
	}
	var old any
	if held != nil {
		old = held()
	}
	kept := map[string][]any{}
	for _, leaf := range Leaves(old, prefix, secret) {
		at := place(leaf.Where)
		kept[at] = append(kept[at], leaf.Value)
	}
	var bad []string
	for _, leaf := range masked {
		there := kept[place(leaf.Where)]
		if !slices.ContainsFunc(there, func(prior any) bool { return same(prior, leaf.Value) }) && WriteBack(leaf.Path, leaf.Value, there) {
			bad = append(bad, leaf.Path)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return &MaskError{Paths: bad}
}

// MaskError reports a rejected write that attempted to save masked copies in place of real credentials.
type MaskError struct {
	Paths    []string
	Variable string
}

func (e *MaskError) Error() string {
	if e.Variable != "" {
		return fmt.Sprintf("icebath did not save %s because the value is a masked copy, not the actual key. Enter the real key, or "+
			"leave %s unchanged.", e.Variable, e.Variable)
	}
	switch len(e.Paths) {
	case 0:
		return "The value contains a masked copy of a key, not the actual key, so nothing was saved. Enter the real key or a ${NAME} " +
			"variable reference."
	case 1:
		return e.Paths[0] + " contains a masked copy of a key, not the actual key, so nothing was saved. Enter the real key or a ${NAME} " +
			"variable reference."
	}
	shown := strs.And(e.Paths)
	if more := len(e.Paths) - shownPaths; more > 0 {
		shown = strings.Join(e.Paths[:shownPaths], ", ") + " and " + strs.Number(float64(more)) + " more"
	}
	return shown + " contain masked copies of keys, not the actual keys, so nothing was saved. Enter the real keys or ${NAME} " +
		"variable references."
}

// part represents a child entry inside a list or map during traversal.
type part struct {
	name, where, kind string
	value             any
}

// walk recursively visits every node, collecting credential leaves.
func walk(node any, path, where []string, secret func(path []string) bool, out *[]Leaf) {
	for _, child := range parts(node) {
		at := append(slices.Clip(path), child.name)
		spot := append(slices.Clip(where), child.where)
		if !container(child.value) && secret(slices.Clone(at)) {
			*out = append(*out, Leaf{Path: typed(at), Where: spot, Value: child.value})
			continue
		}
		walk(child.value, at, spot, secret, out)
	}
}

// parts returns the sorted map entries or ordered slice/array elements of node, or nil for scalars and byte slices.
func parts(node any) []part {
	v := deref(reflect.ValueOf(node))
	switch v.Kind() {
	case reflect.Map:
		out := make([]part, 0, v.Len())
		for entry := v.MapRange(); entry.Next(); {
			key := entry.Key().Interface()
			name := fmt.Sprint(key)
			out = append(out, part{name: name, where: name, kind: fmt.Sprintf("%T", key), value: entry.Value().Interface()})
		}
		slices.SortFunc(out, func(a, b part) int { return cmp.Or(strings.Compare(a.name, b.name), strings.Compare(a.kind, b.kind)) })
		return out
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return nil
		}
		out := make([]part, v.Len())
		for i := range v.Len() {
			item := v.Index(i).Interface()
			out[i] = part{name: strconv.Itoa(i), where: identity(item), value: item}
		}
		return out
	}
	return nil
}

// container reports whether value is a map, slice, or non-byte array.
func container(value any) bool {
	v := deref(reflect.ValueOf(value))
	switch v.Kind() {
	case reflect.Map:
		return true
	case reflect.Slice, reflect.Array:
		return v.Type().Elem().Kind() != reflect.Uint8
	}
	return false
}

// identity returns a stable list-item identifier (e.g. [name=a]) using the first scalar field in identities, or [*].
func identity(item any) string {
	v := deref(reflect.ValueOf(item))
	if v.Kind() != reflect.Map {
		return "[*]"
	}
	for _, field := range identities {
		if text, ok := identifier(field, v); ok {
			return "[" + field + "=" + text + "]"
		}
	}
	return "[*]"
}

// identifier returns the string representation of field in a map item if it is a string, integer, or bool.
func identifier(field string, item reflect.Value) (string, bool) {
	keys, name := item.Type().Key(), reflect.ValueOf(field)
	switch {
	case name.Type().AssignableTo(keys):
	case keys.Kind() == reflect.String:
		name = name.Convert(keys)
	default:
		return "", false
	}
	held := item.MapIndex(name)
	if !held.IsValid() {
		return "", false
	}
	switch v := deref(held); v.Kind() {
	case reflect.String:
		return v.String(), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), true
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), true
	}
	return "", false
}

// named checks whether the last non-index path segment is a credential according to Secret.
func named(path []string) bool {
	for i := len(path) - 1; i >= 0; i-- {
		if !index(path[i]) {
			return Secret(path[i])
		}
	}
	return false
}

// typed joins path segments with dots, escaping literal dots as \..
func typed(path []string) string {
	escaped := make([]string, len(path))
	for i, name := range path {
		escaped[i] = strings.ReplaceAll(name, ".", `\.`)
	}
	return strings.Join(escaped, ".")
}

// place encodes a location slice into a unique comparable key.
func place(where []string) string {
	quoted := make([]string, len(where))
	for i, at := range where {
		quoted[i] = strconv.Quote(at)
	}
	return strings.Join(quoted, ".")
}

// same reports whether two values are equal, comparing string-like values directly and others with DeepEqual.
func same(a, b any) bool {
	at, aText := textOf(a)
	bt, bText := textOf(b)
	if aText || bText {
		return aText && bText && at == bt
	}
	return reflect.DeepEqual(a, b)
}
