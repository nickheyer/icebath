package jsonx

import (
	"math"
	"math/big"
	"unicode/utf8"
)

// Equal reports whether a and b are equal under Python == semantics for values decoded by DecodeLoose or classified by KindOf. Bools,
// ints, and floats compare numerically across types, strings compare by code point, lists compare element-wise, and dicts compare by
// key and value. Top-level NaN is unequal while nested NaN matches NaN at the same path. Unsupported types or nesting deeper than 10000
// levels compare unequal.
func Equal(a, b any) bool {
	return equal(a, b, 0)
}

// equal compares a and b at nesting depth.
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

// sameNumber compares bools, ints, and floats by exact numerical value. When nested is true, NaN equals NaN.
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

// exactFloat reports whether float f equals the bool or int p.
func exactFloat(p pyValue, f float64) bool {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	return new(big.Float).SetInt(p.exact()).Cmp(big.NewFloat(f)) == 0
}

// sameText reports whether a and b have identical Python code points.
func sameText(a, b string) bool {
	if a == b {
		return true
	}
	if utf8.ValidString(a) && utf8.ValidString(b) {
		return false
	}
	return canonical(a) == canonical(b)
}

// find looks up key in a dict by matching Python code points.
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
