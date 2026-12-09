package jsonx

import (
	"math"
	"math/big"
	"unicode/utf8"
)

// Equal reports whether a == b holds in Python for two values json.loads returned, and for Go values KindOf reads the same way. A
// bool, an int and a float compare by exact value across the three types, so true equals 1 and 1.0, and an int equals a float only
// when the float is exactly that int. Text compares by code points, a list by its items in order, and an object by its keys and
// values in any key order. A NaN at the top never equals anything, while a NaN inside a list or an object equals another NaN at the
// same place. Python compares list items and dict values by identity first, and json.loads returns one shared NaN object for every
// NaN literal. A value with no Python JSON type equals nothing, and values nested more than 10000 levels deep compare unequal.
func Equal(a, b any) bool {
	return equal(a, b, 0)
}

// equal compares a and b nested depth levels deep, where depth 0 is the top.
func equal(a, b any, depth int) bool {
	if depth > maxDepth {
		return false
	}
	p, q := classify(a), classify(b)
	if p.numeric() && q.numeric() {
		return sameNumber(p, q, depth > 0)
	}
	if p.kind != q.kind {
		return false
	}
	switch p.kind {
	case KindNone:
		return true
	case KindStr:
		return sameText(p.text, q.text)
	case KindList:
		x, y := items(p.inner), items(q.inner)
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equal(x[i], y[i], depth+1) {
				return false
			}
		}
		return true
	case KindDict:
		keys, get := entries(p.inner)
		others, lookup := entries(q.inner)
		if len(keys) != len(others) {
			return false
		}
		for _, key := range keys {
			value, _ := get(key)
			other, ok := find(others, lookup, key)
			if !ok || !equal(value, other, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

// sameNumber compares two bools, ints or floats by exact value. Inside a list or an object, nested is set and a NaN equals a NaN.
func sameNumber(p, q pyValue, nested bool) bool {
	switch {
	case p.kind == KindFloat && q.kind == KindFloat:
		return p.float == q.float || nested && math.IsNaN(p.float) && math.IsNaN(q.float)
	case p.kind == KindFloat:
		return exactFloat(q, p.float)
	case q.kind == KindFloat:
		return exactFloat(p, q.float)
	case p.large == nil && q.large == nil:
		return p.whole == q.whole
	}
	return p.exact().Cmp(q.exact()) == 0
}

// exactFloat reports whether the float f is exactly the bool or int p.
func exactFloat(p pyValue, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	return new(big.Float).SetInt(p.exact()).Cmp(big.NewFloat(f)) == 0
}

// sameText reports whether two texts have the same Python code points.
func sameText(a, b string) bool {
	if a == b {
		return true
	}
	if utf8.ValidString(a) && utf8.ValidString(b) {
		return false
	}
	return canonical(a) == canonical(b)
}

// find returns the value at key in a dict with the given keys and lookup, matching keys by Python code points.
func find(keys []string, lookup func(string) (any, bool), key string) (any, bool) {
	if value, ok := lookup(key); ok {
		return value, true
	}
	if utf8.ValidString(key) {
		return nil, false
	}
	for _, other := range keys {
		if sameText(key, other) {
			return lookup(other)
		}
	}
	return nil, false
}
