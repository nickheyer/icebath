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

// Form of the words that follow the count in the language, by its CLDR cardinal rules. Other for a text whose words follow no count and
// for a count that is no number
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

// Form a place in an order takes in the language, by its CLDR ordinal rules: 1st, 2nd, 3rd, 4th in English
func (l *Language) ordinal(n int) plural.Form {
	return plural.Ordinal.MatchPlural(l.tag, int(math.Abs(float64(n)))%10_000_000, 0, 0, 0, 0)
}

// Operands the plural rules read of a count: its whole part, the count of its visible fraction digits with and without trailing zeros,
// and those digits with and without them, each kept below ten million as the rules allow
func operands(count any) (i, v, w, f, t int, ok bool) {
	value := reflect.ValueOf(count)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n := value.Int()
		if n < 0 {
			n = -n
		}
		return int(n % 10_000_000), 0, 0, 0, 0, true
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

// Forms each language's words take for whole counts, by its id
var needed sync.Map

// Forms the words of the language take by its CLDR cardinal rules, in the order of CLDR: those of the whole counts, and other always, the
// form every plural falls back to and, in a language whose whole counts all take another (Russian, Ukrainian), the form of a count with a
// fraction, such as the 1.5 seconds of a length of time. What a plural entry of its catalog must hold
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
