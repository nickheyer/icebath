package credential

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How many keys a MaskError names before it counts the rest
const shownPaths = 5

// Fields an item of a list is known by wherever it stands in the list, the first one it holds winning
var identities = []string{"name", "id", "key"}

// A credential inside a value of the settings: a part that a name or a declaration says holds a key, and that holds no list or table
type Leaf struct {
	// Key of the part as it is typed: its parts joined by dots, a dot inside a part written \. and an item of a list by its place
	Path string
	// Where the part is, a place that stays when items of a list are removed or moved: an item of a list by its name, id or key, as
	// [name=a], or as [*] when it holds none
	Where []string
	// What the part holds
	Value any
}

// The credentials inside a value of the settings held at the key whose parts the prefix gives, each part as it is named, its dots not
// escaped. A credential is a part that holds no list or table and that the test says holds a key, listed in the order of the value with
// the names of a table sorted. The test is handed the parts of the key of a part, an item of a list by its place; a nil test reads the
// last part that is not the place of an item in a list by Secret. A value that is no list or table is itself a credential when the test
// says so of the prefix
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

// Refusal of a write of a value of the settings at the key whose parts the prefix gives when it puts a masked copy of a key where a
// credential is kept, a *MaskError naming every such key, nil when it puts none. held reads what the settings hold at the key now; it is
// called only when some credential of the value may be a mask, and nil holds nothing. A mask already held at the same place, which stays
// when items of a list beside it are removed or moved, is kept as it is; the same mask at any other place is refused. A password is
// refused a marker, or a masked copy of a password held at its place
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

// Refusal of a write that puts a masked copy of a key where a credential is kept, which writes nothing: the keys of every such place, or
// the variable of the .env the write was for
type MaskError struct {
	Paths    []string
	Variable string
}

func (e *MaskError) Error() string {
	if e.Variable != "" {
		return fmt.Sprintf("icebath did not save %s, because the value is a masked copy of a key, not the key itself. Enter the real key, or "+
			"leave %s as it is.", e.Variable, e.Variable)
	}
	switch len(e.Paths) {
	case 0:
		return "The value holds a masked copy of a key, not the key itself, so nothing was saved. Enter the real key, or a ${NAME} reference " +
			"to a variable that holds it."
	case 1:
		return e.Paths[0] + " holds a masked copy of a key, not the key itself, so nothing was saved. Enter the real key, or a ${NAME} " +
			"reference to a variable that holds it."
	}
	shown := strs.And(e.Paths)
	if more := len(e.Paths) - shownPaths; more > 0 {
		shown = strings.Join(e.Paths[:shownPaths], ", ") + " and " + strs.Number(float64(more)) + " more"
	}
	return shown + " hold masked copies of keys, not the keys themselves, so nothing was saved. Enter the real keys, or ${NAME} " +
		"references to variables that hold them."
}

// One part inside a list or a table: its name in the key, a place in a list by its digits, and where it is
type part struct {
	name, where, kind string
	value             any
}

// Visits every part inside the node, listing each credential and walking into each other part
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

// The parts inside a list or a table: the entries of a table by their names sorted, the items of a list in order; none inside a value that
// is neither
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

// Whether a value is a list or a table, which a credential never is: raw bytes are one value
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

// Where an item of a list is, by the first of its name, id and key that holds text, a whole number or a switch, such as [name=a], so it
// stays the same place when items before it are removed or moved; [*] for an item that is no table or holds none of them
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

// The value of the field of a table item as its place in a list reads it, false when the item has no such field or the field holds no
// text, whole number or switch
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

// Whether the part at the path is a credential by its name: the last part of the path that is not the place of an item in a list, by Secret
func named(path []string) bool {
	for i := len(path) - 1; i >= 0; i-- {
		if !index(path[i]) {
			return Secret(path[i])
		}
	}
	return false
}

// Key of the parts as it is typed: joined by dots, a dot inside a part written \.
func typed(path []string) string {
	escaped := make([]string, len(path))
	for i, name := range path {
		escaped[i] = strings.ReplaceAll(name, ".", `\.`)
	}
	return strings.Join(escaped, ".")
}

// One text for a place, which no other place shares
func place(where []string) string {
	quoted := make([]string, len(where))
	for i, at := range where {
		quoted[i] = strconv.Quote(at)
	}
	return strings.Join(quoted, ".")
}

// Whether two values are equal: text by its characters, anything else by its whole value
func same(a, b any) bool {
	at, aText := textOf(a)
	bt, bText := textOf(b)
	if aText || bText {
		return aText && bText && at == bt
	}
	return reflect.DeepEqual(a, b)
}
