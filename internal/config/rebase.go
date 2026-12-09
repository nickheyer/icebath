package config

import (
	"encoding"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

// What a write made through a session's own view of the settings lands on the file. A session that leaves the user's settings out, or fixes
// some of them for its run, reads a key as its view has it, and the operator may change the file while it runs. A write of a value the
// session read and changed must land only its change on the value the file holds then: never what the operator changed since reverted,
// and never a branch the operator took out brought back

// Shape of a value as a write through a session's view sees it
type shape uint8

const (
	leafShape shape = iota
	mappingShape
	listShape
)

func shapeOf(value any) shape {
	switch value.(type) {
	case map[string]any:
		return mappingShape
	case []any:
		return listShape
	}
	return leafShape
}

// Value the file holds under a key once a write through a session's view lands on it. live is what the file holds now, nil for nothing;
// desired what the write asks for; base what the session's view read before the write changed it; frozen what of base was the operator's
// own when the session's view was made: nil or a mapping of no names for nothing, as a session that leaves the user's settings out passes
// (its view is the defaults, which never were the operator's; defaultBranch gives the rest of a view that holds some), and any other value
// for the key the operator held, an empty list among them. A write that changes nothing gives live. A mapping or a list base held whose
// place the file no longer holds as one, the operator took out or wrote over, so live is kept, unless it never was the operator's own, in
// neither live nor frozen: the write then changes the default base held. Mappings are merged name by name, each name desired holds that base
// does not added and each name desired changed merged again, the others left as live has them. Of a list, the items base held and desired
// dropped are taken out of live and the items desired added are added after the items live keeps. Anything else gives desired
func threeWay(live, desired, base, frozen any) any {
	live, desired, base, frozen = branched(live), branched(desired), branched(base), branched(frozen)
	if !equal(desired, base) {
		if kind := shapeOf(base); kind != leafShape && shapeOf(live) != kind {
			if live != nil || owns(frozen) {
				return live
			}
			live = copied(base)
		}
	}
	return landed(live, desired, base, frozen)
}

// Whether the operator held the key whose frozen value this is: any value but nothing and a mapping of no names
func owns(frozen any) bool {
	if m, mapping := frozen.(map[string]any); mapping {
		return len(m) > 0
	}
	return frozen != nil
}

// threeWay below the key, its values as branched gives them and the place of the key itself settled: frozen counts a name it holds as the
// operator's, whatever value it holds there
func landed(live, desired, base, frozen any) any {
	if equal(desired, base) {
		return copied(live)
	}
	want, wantMapping := desired.(map[string]any)
	was, baseMapping := base.(map[string]any)
	now, liveMapping := live.(map[string]any)
	if wantMapping && baseMapping && liveMapping {
		mine, _ := frozen.(map[string]any)
		out, _ := copied(now).(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(want)) {
			value := want[name]
			before, known := was[name]
			switch {
			case !known:
				out[name] = copied(value)
				continue
			case equal(value, before):
				continue
			}
			current, there := now[name]
			if kind := shapeOf(before); kind != leafShape && shapeOf(current) != kind {
				// The operator took the branch out or wrote over it since: what the file holds stands
				if _, kept := mine[name]; there || kept {
					continue
				}
				// A branch only the defaults held: the change is made to the default
				current = copied(before)
			}
			out[name] = landed(current, value, before, mine[name])
		}
		return out
	}
	wantItems, wantList := desired.([]any)
	wasItems, baseList := base.([]any)
	nowItems, liveList := live.([]any)
	if wantList && baseList && liveList {
		var dropped []any
		for _, item := range wasItems {
			if !holds(wantItems, item) {
				dropped = append(dropped, item)
			}
		}
		out := make([]any, 0, len(nowItems)+len(wantItems))
		for _, item := range nowItems {
			if !holds(dropped, item) {
				out = append(out, copied(item))
			}
		}
		// The items live keeps, before any is added, decide what is new
		kept := len(out)
		for _, item := range wantItems {
			if !holds(wasItems, item) && !holds(out[:kept], item) {
				out = append(out, copied(item))
			}
		}
		return out
	}
	return copied(desired)
}

// Whether the items hold the value, as equal judges them
func holds(items []any, value any) bool {
	return slices.ContainsFunc(items, func(item any) bool { return equal(item, value) })
}

// What of a session's view of a value was the operator's own: the view without each branch still at the default, since a branch the
// defaults gave was never the operator's choice. A name the defaults do not have is kept, one whose value is the default's is dropped, a
// mapping under both is gone through the same way and kept only when something of it is kept, and any other value is kept. nil when
// nothing of the view is kept
func defaultBranch(snapshot, defaults any) any {
	return chosen(branched(snapshot), branched(defaults))
}

// defaultBranch of values as branched gives them
func chosen(snapshot, defaults any) any {
	if equal(snapshot, defaults) {
		return nil
	}
	view, viewMapping := snapshot.(map[string]any)
	given, defaultMapping := defaults.(map[string]any)
	if !viewMapping || !defaultMapping {
		return copied(snapshot)
	}
	kept := map[string]any{}
	for name, value := range view {
		def, declared := given[name]
		switch {
		case !declared:
			kept[name] = copied(value)
		case equal(value, def):
		case shapeOf(value) == mappingShape && shapeOf(def) == mappingShape:
			if branch := chosen(value, def); branch != nil {
				kept[name] = branch
			}
		default:
			// A value of its own, nothing among them, is the operator's
			kept[name] = copied(value)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// Value as a tree of settings, whatever Go types hold it: every mapping a map[string]any keyed by the text of its names, every list but
// bytes a []any, every number an int64, uint64 or float64 and every text and toggle a string and a bool, all the way down, each a copy, so
// that values written by code compare and merge as the file holds them. A nil list or mapping is an empty one, as the file writes it. A
// value that says itself how it is written, and a time.Duration, which the file holds as text, are kept as they are, as is anything else
func branched(value any) any {
	switch v := value.(type) {
	case nil, string, bool, int, int64, uint64, float64, time.Duration, yaml.Marshaler, encoding.TextMarshaler:
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			out[name] = branched(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = branched(item)
		}
		return out
	}
	r := reflect.ValueOf(value)
	switch r.Kind() {
	case reflect.Map:
		out := make(map[string]any, r.Len())
		for each := r.MapRange(); each.Next(); {
			out[fmt.Sprint(each.Key().Interface())] = branched(each.Value().Interface())
		}
		return out
	case reflect.Slice, reflect.Array:
		if r.Type().Elem().Kind() == reflect.Uint8 {
			return value
		}
		out := make([]any, r.Len())
		for i := range r.Len() {
			out[i] = branched(r.Index(i).Interface())
		}
		return out
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return r.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return r.Uint()
	case reflect.Float32, reflect.Float64:
		return r.Float()
	case reflect.String:
		return r.String()
	case reflect.Bool:
		return r.Bool()
	case reflect.Pointer:
		if r.IsNil() {
			return nil
		}
		return branched(r.Elem().Interface())
	}
	return value
}
