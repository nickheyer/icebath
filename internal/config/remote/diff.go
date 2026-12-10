package remote

import (
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// pathValue pairs a Path with the value assigned to it.
type pathValue struct {
	path  Path
	value any
}

// pathMap stores path-value pairs in insertion order with O(1) key lookup.
type pathMap struct {
	entries []pathValue
	index   map[string]int
}

func pathKey(p Path) string {
	var b strings.Builder
	for _, s := range p {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	return b.String()
}

func (m *pathMap) set(p Path, v any) {
	if m.index == nil {
		m.index = map[string]int{}
	}
	k := pathKey(p)
	if i, ok := m.index[k]; ok {
		m.entries[i].value = v
		return
	}
	m.index[k] = len(m.entries)
	m.entries = append(m.entries, pathValue{append(Path{}, p...), v})
}

func (m *pathMap) get(p Path) (any, bool) {
	if m.index == nil {
		return nil, false
	}
	i, ok := m.index[pathKey(p)]
	if !ok {
		return nil, false
	}
	return m.entries[i].value, true
}

func (m *pathMap) has(p Path) bool {
	_, ok := m.get(p)
	return ok
}

func (m *pathMap) update(o *pathMap) {
	for _, e := range o.entries {
		m.set(e.path, e.value)
	}
}

func sorted(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

// jsonEqual compares two JSON-like values, treating exact numbers equivalently and keeping bools distinct from numbers.
func jsonEqual(a, b any) bool {
	ab, aBool := a.(bool)
	bb, bBool := b.(bool)
	if aBool || bBool {
		return aBool && bBool && ab == bb
	}
	if an, ok := number(a); ok {
		bn, ok := number(b)
		return ok && numberEqual(an, bn)
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !jsonEqual(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, jsonEqual)
	case string:
		y, ok := b.(string)
		return ok && x == y
	case nil:
		return b == nil
	}
	return false
}

// number normalizes numeric values to *big.Int (when exact) or float64.
func number(v any) (any, bool) {
	switch n := v.(type) {
	case int:
		return big.NewInt(int64(n)), true
	case int64:
		return big.NewInt(n), true
	case uint64:
		return new(big.Int).SetUint64(n), true
	case float64:
		if n == math.Trunc(n) && !math.IsInf(n, 0) && math.Abs(n) < 1<<63 {
			return big.NewInt(int64(n)), true
		}
		return n, true
	}
	return nil, false
}

func numberEqual(a, b any) bool {
	ai, aInt := a.(*big.Int)
	bi, bInt := b.(*big.Int)
	if aInt && bInt {
		return ai.Cmp(bi) == 0
	}
	af, aFloat := a.(float64)
	bf, bFloat := b.(float64)
	return aFloat && bFloat && af == bf
}

// diff computes the minimal set of path assignments and unsets to transform base into next.
func diff(base, next map[string]any, prefix Path) (*pathMap, []Path) {
	sets := &pathMap{}
	var unsets []Path
	for _, key := range sorted(next) {
		value := next[key]
		p := extend(prefix, key)
		old, inBase := base[key]
		oldMap, oldIsMap := old.(map[string]any)
		newMap, newIsMap := value.(map[string]any)
		switch {
		case !inBase:
			sets.set(p, value)
		case oldIsMap && newIsMap:
			s, u := diff(oldMap, newMap, p)
			sets.update(s)
			unsets = append(unsets, u...)
		case !jsonEqual(old, value):
			sets.set(p, value)
		}
	}
	for _, key := range sorted(base) {
		if _, ok := next[key]; !ok {
			unsets = append(unsets, extend(prefix, key))
		}
	}
	return sets, unsets
}

// leaves records every leaf entry of value under prefix into out.
func leaves(value map[string]any, prefix Path, out *pathMap) {
	for _, key := range sorted(value) {
		p := extend(prefix, key)
		if child, ok := value[key].(map[string]any); ok && len(child) > 0 {
			leaves(child, p, out)
			continue
		}
		out.set(p, value[key])
	}
}

func clone(v any) any {
	switch c := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(c))
		for k, item := range c {
			out[k] = clone(item)
		}
		return out
	case []any:
		out := make([]any, len(c))
		for i, item := range c {
			out[i] = clone(item)
		}
		return out
	}
	return v
}

func cloneDoc(m map[string]any) map[string]any {
	out, _ := clone(m).(map[string]any)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

// apply mutates doc in place with sets and unsets, preserving existing maps when setting an empty map.
func apply(doc map[string]any, sets *pathMap, unsets []Path) {
	for _, e := range sets.entries {
		if m, ok := e.value.(map[string]any); ok && len(m) == 0 {
			if cur, found := lookup(doc, e.path); found {
				if _, isMap := cur.(map[string]any); isMap {
					continue
				}
			}
		}
		put(doc, e.path, clone(e.value))
	}
	for _, p := range unsets {
		pop(doc, p)
	}
}

func put(doc map[string]any, path Path, value any) {
	node := doc
	for _, seg := range path[:len(path)-1] {
		next, ok := node[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			node[seg] = next
		}
		node = next
	}
	node[path[len(path)-1]] = value
}

func pop(doc map[string]any, path Path) bool {
	node := doc
	for _, seg := range path[:len(path)-1] {
		next, ok := node[seg].(map[string]any)
		if !ok {
			return false
		}
		node = next
	}
	if _, ok := node[path[len(path)-1]]; ok {
		delete(node, path[len(path)-1])
		return true
	}
	return false
}

func lookup(doc map[string]any, path Path) (any, bool) {
	if doc == nil {
		return nil, false
	}
	var node any = doc
	for _, seg := range path {
		m, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		if node, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return node, true
}

// touched traverses path and any nested map entries, invoking visit on each.
func touched(path Path, value any, visit func(Path, any) bool) bool {
	if !visit(path, value) {
		return false
	}
	if m, ok := value.(map[string]any); ok {
		for _, k := range sorted(m) {
			if !touched(extend(path, k), m[k], visit) {
				return false
			}
		}
	}
	return true
}

// writeCheck returns the first lock blocking sets or unsets, or false if all changes are permitted.
func writeCheck(sets *pathMap, unsets []Path, locks []Lock) (Lock, bool) {
	for _, p := range unsets {
		if lock, ok := covering(locks, p); ok {
			return lock, true
		}
	}
	var refused Lock
	var found bool
	for _, e := range sets.entries {
		touched(e.path, e.value, func(t Path, value any) bool {
			for _, lock := range locks {
				_, isMap := value.(map[string]any)
				if Covers(lock.Path, t) || len(t) < len(lock.Path) && Covers(t, lock.Path) && !isMap {
					refused, found = lock, true
					return false
				}
			}
			return true
		})
		if found {
			return refused, true
		}
	}
	return Lock{}, false
}

// encodeChanges encodes sets and unsets into wire-format maps and path strings.
func encodeChanges(sets *pathMap, unsets []Path) (map[string]any, []string) {
	setBody := make(map[string]any, len(sets.entries))
	for _, e := range sets.entries {
		setBody[Encode(e.path)] = e.value
	}
	unsetBody := make([]string, len(unsets))
	for i, p := range unsets {
		unsetBody[i] = Encode(p)
	}
	return setBody, unsetBody
}
