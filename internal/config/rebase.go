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

// Three-way merge for writes made through a session Config overlay while the operator may concurrently edit the backing file.

// shape classifies a value's structural type for three-way merging.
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

// threeWay merges desired (written from base) onto live using frozen as the original operator value.
// Unchanged values keep live. Operator-deleted or replaced branches stay deleted or replaced unless neither live nor frozen owned them.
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

// owns reports whether frozen represents a non-empty operator-owned value.
func owns(frozen any) bool {
	if m, mapping := frozen.(map[string]any); mapping {
		return len(m) > 0
	}
	return frozen != nil
}

// landed recursively merges normalized values below the top-level key.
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
				// The operator deleted or replaced this branch, so preserve the live file value.
				if _, kept := mine[name]; there || kept {
					continue
				}
				// Apply edits against the default branch when neither live nor frozen owned it.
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
		// Live items remaining after drops determine whether desired additions are new.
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

// holds reports whether items contains a value equal to value.
func holds(items []any, value any) bool {
	return slices.ContainsFunc(items, func(item any) bool { return equal(item, value) })
}

// defaultBranch strips default-valued branches from snapshot, returning nil if nothing differs from defaults.
func defaultBranch(snapshot, defaults any) any {
	return chosen(branched(snapshot), branched(defaults))
}

// chosen recursively compares normalized snapshot and defaults values.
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
			// Include non-default leaf values (including nil) as operator-owned.
			kept[name] = copied(value)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// branched recursively normalizes maps, slices, and numeric types to canonical Go config representations.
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
