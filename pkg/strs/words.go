package strs

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Number writes n in digits grouped in thousands, with the decimals that n has, up to three
func Number(n float64) string {
	text := strconv.FormatFloat(math.Round(n*1000)/1000, 'f', -1, 64)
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

// Number and the word for what it counts, given in the plural and said in the singular for exactly one: 1 call, 50,000 characters
func Counted(n float64, what string) string {
	if n == 1 {
		what = Singular(what)
	}
	return Number(n) + " " + what
}

// Count of things named in the singular: 1 session, 2 sessions
func Count(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return Number(float64(n)) + " " + Plural(noun)
}

// Place in an order as a number with its ending: 1st, 2nd, 3rd, 4th, 11th, 21st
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

// Place returns a list position in the words a user uses inside a sentence: first, second and third, then the Ordinal form, such as 4th
// or 21st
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

// Count of things named in the singular with the verb after it agreeing, the verb given for one and for several: 1 session matches, 2
// sessions match
func Agreeing(n int, noun, one, many string) string {
	if n == 1 {
		return Count(n, noun) + " " + one
	}
	return Count(n, noun) + " " + many
}

// Singular returns the singular form for a plural word. A short unit such as MB or ms stays unchanged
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

// Word for several of what the singular names
func Plural(word string) string {
	// Each of two nouns a phrase offers, such as commands or patterns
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

// Count of bytes in the largest unit that fits, the units of 1024 for a count they divide and of 1000 for any other: 512 bytes, 1.5 KB, 5 MB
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

// Length of time in words, in the largest unit that divides it: 1 hour, 90 minutes, 1.5 seconds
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

// Rounded writes a length of time in words, rounded down to its largest whole unit, such as how long ago something happened: 45 seconds,
// 3 minutes, 2 days. A length below one second gives "under a second"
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

// About writes a length of time in words, rounded to a whole number in the unit that suits a reader, such as the length or the remaining
// time for a wait: seconds under two minutes, minutes under two hours, hours under two days and days after that, and at least one second
func About(length time.Duration) string {
	for _, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if length >= 2*unit {
			// Round gives the longest duration, no whole count of the unit, for a length within half a unit of it
			if rounded := length.Round(unit); rounded%unit == 0 {
				return Span(rounded)
			}
			return Span(length.Truncate(unit))
		}
	}
	return Span(max(length.Round(time.Second), time.Second))
}

// Length of time in the short form a tally reads in, in its largest two units: 250ms, 1.5s, 3m05s, 2h07m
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

// When writes a moment in the local time zone: the time for today, the day for this year, otherwise the day and the year. A zero time
// gives an empty string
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

// On writes a moment the way a sentence puts it after a verb, in the local time zone: at the time for today, on the day for this year,
// otherwise on the day and the year. A zero time gives an empty string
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

// Future or past time in words: now, in 5 minutes, 3 hours ago, or the day and time beyond a day either way, and no text for a zero time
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
	// A part of a minute left counts as a minute, so a time a minute away reads in 1 minute
	return "in " + Span((d + time.Minute - 1).Truncate(time.Minute))
}

// Bytes writes a whole byte count in the largest unit that fits and treats a negative count as zero: 512 bytes, 1.5 KB, 5 MB
func Bytes(n int64) string { return Size(float64(max(n, 0))) }

// Money writes an amount in dollars with cents, or with four decimals for an amount under one cent
func Money(f float64) string {
	switch {
	case f <= 0:
		return "$0.00"
	case f < 0.01:
		return fmt.Sprintf("$%.4f", f)
	}
	return fmt.Sprintf("$%.2f", f)
}
