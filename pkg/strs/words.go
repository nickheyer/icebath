package strs

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Number formats n with thousands separators and up to three decimal places.
func Number(n float64) string {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	rounded := n
	if math.Abs(n) < 1e16 {
		rounded = math.Round(n*1000) / 1000
	}
	if rounded == 0 {
		rounded = 0
	}
	text := strconv.FormatFloat(rounded, 'f', -1, 64)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	whole, fraction, _ := strings.Cut(text, ".")
	var grouped []string
	for len(whole) > 3 {
		grouped = append(grouped, whole[len(whole)-3:])
		whole = whole[:len(whole)-3]
	}
	grouped = append(grouped, whole)
	slices.Reverse(grouped)
	text = sign + strings.Join(grouped, ",")
	if fraction != "" {
		text += "." + fraction
	}
	return text
}

// Counted formats n with the plural noun what, singularizing what when n == 1.
func Counted(n float64, what string) string {
	if n == 1 {
		what = Singular(what)
	}
	return Number(n) + " " + what
}

// Count formats n with the singular noun, pluralizing it unless n == 1.
func Count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return Number(float64(n)) + " " + Plural(noun)
}

// Ordinal formats n with its English ordinal suffix (1st, 2nd, 3rd, 4th, 11th, 21st).
func Ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// Place returns "first", "second", or "third" for 1-3, and Ordinal(n) for other values.
func Place(n int) string {
	switch n {
	case 1:
		return "first"
	case 2:
		return "second"
	case 3:
		return "third"
	}
	return Ordinal(n)
}

// Agreeing formats Count(n, noun) followed by one when n == 1 or many otherwise.
func Agreeing(n int, noun, one, many string) string {
	if n == 1 {
		return Count(n, noun) + " " + one
	}
	return Count(n, noun) + " " + many
}

// Singular converts a plural English noun to singular form, leaving short units (<= 3 bytes) such as MB or ms unchanged.
func Singular(word string) string {
	if first, rest, ok := strings.Cut(word, " or "); ok {
		return Singular(first) + " or " + Singular(rest)
	}
	switch {
	case len(word) <= 3:
		return word
	case strings.HasSuffix(word, "ies"):
		return strings.TrimSuffix(word, "ies") + "y"
	case strings.HasSuffix(word, "sses"), strings.HasSuffix(word, "ches"), strings.HasSuffix(word, "shes"), strings.HasSuffix(word, "xes"):
		return strings.TrimSuffix(word, "es")
	case strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss"):
		return strings.TrimSuffix(word, "s")
	}
	return word
}

// Plural returns the English plural form of a singular noun.
func Plural(word string) string {
	// Pluralize both sides of "a or b" phrases such as "command or pattern".
	if first, rest, ok := strings.Cut(word, " or "); ok {
		return Plural(first) + " or " + Plural(rest)
	}
	switch {
	case strings.HasSuffix(word, "s"), strings.HasSuffix(word, "x"), strings.HasSuffix(word, "ch"), strings.HasSuffix(word, "sh"):
		return word + "es"
	case len(word) > 1 && strings.HasSuffix(word, "y") && !strings.ContainsRune("aeiou", rune(word[len(word)-2])):
		return strings.TrimSuffix(word, "y") + "ies"
	}
	return word + "s"
}

// Size formats a byte count in the largest fitting unit (1024-based for exact multiples of 1024, 1000-based otherwise).
func Size(n float64) string {
	base := 1000.0
	if n >= 1024 && math.Mod(n, 1024) == 0 {
		base = 1024
	}
	units := []string{"bytes", "KB", "MB", "GB", "TB"}
	at := 0
	for math.Abs(n) >= base && at < len(units)-1 {
		n /= base
		at++
	}
	if at == 0 {
		return Counted(n, units[0])
	}
	return Number(math.Round(n*10)/10) + " " + units[at]
}

// Span formats length in the largest unit that divides it evenly, or in milliseconds/seconds otherwise.
func Span(length time.Duration) string {
	for _, unit := range []struct {
		length time.Duration
		name   string
	}{{24 * time.Hour, "days"}, {time.Hour, "hours"}, {time.Minute, "minutes"}, {time.Second, "seconds"}} {
		if length != 0 && length%unit.length == 0 {
			return Counted(float64(length/unit.length), unit.name)
		}
	}
	if length == 0 {
		return "0 seconds"
	}
	if length > -time.Second && length < time.Second {
		return Counted(float64(length)/float64(time.Millisecond), "milliseconds")
	}
	return Counted(length.Seconds(), "seconds")
}

// Rounded formats length truncated to its largest unit (days, hours, minutes, or seconds), or "under a second" below one second.
func Rounded(length time.Duration) string {
	for _, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if length >= unit {
			return Span(length.Truncate(unit))
		}
	}
	if length < time.Second {
		return "under a second"
	}
	return Span(length.Truncate(time.Second))
}

// About formats length rounded to an approximate human-readable unit (at least one second).
func About(length time.Duration) string {
	for _, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if length >= 2*unit {
			// Round can return a value not divisible by unit near half-unit boundaries; fall back to Truncate.
			if rounded := length.Round(unit); rounded%unit == 0 {
				return Span(rounded)
			}
			return Span(length.Truncate(unit))
		}
	}
	return Span(max(length.Round(time.Second), time.Second))
}

// Elapsed formats d in compact two-unit notation (250ms, 1.5s, 3m05s, 2h07m).
func Elapsed(d time.Duration) string {
	switch {
	case d < 0:
		return "0s"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// When formats at in the local time zone as time today, month/day this year, or month/day/year otherwise (empty for zero times).
func When(at time.Time) string {
	if at.IsZero() || at.Unix() == 0 {
		return ""
	}
	at = at.Local()
	now := time.Now()
	switch {
	case at.Year() == now.Year() && at.YearDay() == now.YearDay():
		return at.Format("15:04")
	case at.Year() == now.Year():
		return at.Format("Jan 2")
	}
	return at.Format("Jan 2 2006")
}

// On formats at as a prepositional phrase ("at 15:04" or "on Jan 2"), returning "" for zero times.
func On(at time.Time) string {
	switch text := When(at); {
	case text == "":
		return ""
	case strings.Contains(text, ":"):
		return "at " + text
	default:
		return "on " + text
	}
}

// Relative formats at relative to now ("now", "in 5 minutes", "3 hours ago", or date/time beyond 24 hours, or "" for zero times).
func Relative(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	d := time.Until(at)
	switch {
	case d > -time.Minute && d < time.Minute:
		return "now"
	case d <= -24*time.Hour || d >= 24*time.Hour:
		return at.Local().Format("Mon Jan 2 15:04")
	case d < 0:
		return Span(-d.Truncate(time.Minute)) + " ago"
	}
	// Round positive sub-day durations up to the next minute.
	return "in " + Span((d + time.Minute - 1).Truncate(time.Minute))
}

// Bytes formats a non-negative byte count using Size, clamping negative values to zero.
func Bytes(n int64) string { return Size(float64(max(n, 0))) }

// Money formats f in dollars with two decimal places, or four places when positive and under one cent.
func Money(f float64) string {
	switch {
	case f <= 0:
		return "$0.00"
	case f < 0.01:
		return fmt.Sprintf("$%.4f", f)
	}
	return fmt.Sprintf("$%.2f", f)
}
