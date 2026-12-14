package lang

import (
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/text/feature/plural"
)

// form returns the CLDR cardinal plural form for count in l, defaulting to plural.Other.
func (l *Language) form(count any, isPlural bool) plural.Form {
	if !isPlural {
		return plural.Other
	}
	i, v, w, f, t, ok := operands(count)
	if !ok {
		return plural.Other
	}
	return plural.Cardinal.MatchPlural(l.tag, i, v, w, f, t)
}

// absMod10M returns |n| % 10_000_000 without signed negation overflow at math.MinInt64.
func absMod10M(n int64) int {
	var mag uint64
	if n < 0 {
		mag = uint64(-(n + 1)) + 1
	} else {
		mag = uint64(n)
	}
	return int(mag % 10_000_000)
}

// ordinal returns the CLDR ordinal plural form for n in l.
func (l *Language) ordinal(n int) plural.Form {
	return plural.Ordinal.MatchPlural(l.tag, absMod10M(int64(n)), 0, 0, 0, 0)
}

// operands extracts CLDR plural operands (i, v, w, f, t) from a numeric value, capped below 10 million.
func operands(count any) (i, v, w, f, t int, ok bool) {
	value := reflect.ValueOf(count)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return absMod10M(value.Int()), 0, 0, 0, 0, true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return int(value.Uint() % 10_000_000), 0, 0, 0, 0, true
	case reflect.Float32, reflect.Float64:
		x := math.Abs(value.Float())
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, 0, 0, 0, 0, false
		}
		whole, fraction, _ := strings.Cut(strconv.FormatFloat(x, 'f', -1, 64), ".")
		i, _ = strconv.Atoi(whole[max(0, len(whole)-7):])
		trimmed := strings.TrimRight(fraction, "0")
		if len(fraction) > 7 {
			fraction = fraction[:7]
		}
		if len(trimmed) > 7 {
			trimmed = trimmed[:7]
		}
		f, _ = strconv.Atoi("0" + fraction)
		t, _ = strconv.Atoi("0" + trimmed)
		return i, len(fraction), len(trimmed), f, t, true
	}
	return 0, 0, 0, 0, 0, false
}

// needed caches required plural forms per language ID.
var needed sync.Map

// Needed returns the CLDR cardinal plural forms required for language id, always including plural.Other for fallback and fractional values.
func Needed(id string) []plural.Form {
	if forms, ok := needed.Load(id); ok {
		return forms.([]plural.Form)
	}
	tag := tagOf(id)
	seen := map[plural.Form]bool{plural.Other: true}
	for n := range 1001 {
		seen[plural.Cardinal.MatchPlural(tag, n, 0, 0, 0, 0)] = true
	}
	for _, n := range []int{1_000_000, 2_000_000, 10_000_000 - 1} {
		seen[plural.Cardinal.MatchPlural(tag, n, 0, 0, 0, 0)] = true
	}
	var forms []plural.Form
	for _, named := range formNames {
		if seen[named.form] {
			forms = append(forms, named.form)
		}
	}
	forms = slices.Clip(forms)
	needed.Store(id, forms)
	return forms
}
