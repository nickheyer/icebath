package strs

import (
	"slices"
	"sync"
	"unicode"
)

// folding builds the list Folding returns, on first use.
var folding = sync.OnceValue(func() []rune {
	var runes []rune
	add := func(r rune) {
		if unicode.SimpleFold(r) == r {
			return
		}
		runes = append(runes, r)
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			runes = append(runes, f)
		}
	}
	for _, mapped := range unicode.CaseRanges {
		for r := rune(mapped.Lo); r <= rune(mapped.Hi); r++ {
			add(r)
		}
	}
	for _, span := range unicode.Ll.R16 {
		for r := rune(span.Lo); r <= rune(span.Hi); r += rune(span.Stride) {
			add(r)
		}
	}
	for _, span := range unicode.Ll.R32 {
		for r := rune(span.Lo); r <= rune(span.Hi); r += rune(span.Stride) {
			add(r)
		}
	}
	slices.Sort(runes)
	return slices.Compact(runes)
})

// Folding returns, in order, every rune that simple case folding maps to another rune: the runes unicode.SimpleFold does not return
// unchanged. Most have a case mapping, which lists them in unicode.CaseRanges. The rest fold only through the orbit table package
// unicode keeps to itself, as U+00DF, U+0390 and U+FB05 do, and each orbit there has a lowercase letter in it, so walking the orbits
// from the case mappings and from the lowercase letters reaches every one. The list is shared: callers must not change it.
func Folding() []rune {
	return folding()
}
