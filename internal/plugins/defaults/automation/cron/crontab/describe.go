package crontab

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	monthWords = [13]string{"", "January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November",
		"December"}
	dayWords   = [7]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	whichWords = [6]string{"last", "first", "second", "third", "fourth", "fifth"}
)

// What the expression means in plain English, such as "At 09:00, on Monday to Friday.": its times, its days, months and years, and where
// H or R chose a value, what chose it
func (e *Expr) Describe() string {
	parts := []string{e.times(), e.days()}
	if !e.fields[monthField].star() {
		parts = append(parts, "in "+run(e.fields[monthField].numbers(), func(n int) string { return monthWords[n] }))
	}
	if len(e.fields) > yearField && !e.fields[yearField].star() {
		parts = append(parts, "in "+run(e.fields[yearField].numbers(), strconv.Itoa))
	}
	text := strs.Capital(strings.Join(parts, ", ")) + "."
	var hashed, random []string
	for i := range e.fields {
		if e.hashed[i] {
			hashed = append(hashed, fieldNames[i])
		}
		if e.random[i] {
			random = append(random, fieldNames[i])
		}
	}
	if len(hashed) > 0 {
		text += " The " + strs.And(hashed) + agree(len(hashed), " comes", " come") + " from the job's id, so " +
			agree(len(hashed), "it stays", "they stay") + " the same for this job."
	}
	if len(random) > 0 {
		text += " The " + strs.And(random) + agree(len(random), " is", " are") + " drawn at random for each run."
	}
	return text
}

// The word for one or for several
func agree(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// The times of day: one time or a few, every so many minutes within hours, or the minutes and hours as listed
func (e *Expr) times() string {
	minutes, hours := e.fields[minuteField], e.fields[hourField]
	seconds := field{{kind: 'n', n: 0}}
	if e.Seconds() {
		seconds = e.fields[secondField]
	}
	ms, hs, ss := minutes.numbers(), hours.numbers(), seconds.numbers()
	single := len(ms) == 1 && !minutes.star() && len(ss) == 1 && !seconds.star()
	switch {
	case single && !hours.star() && len(hs) <= 6:
		at := make([]string, len(hs))
		for i, h := range hs {
			at[i] = clockText(h, ms[0], ss[0])
		}
		return "at " + strs.And(at)
	case single && hours.star() && ss[0] != 0:
		return fmt.Sprintf("at second %d of minute %d of every hour", ss[0], ms[0])
	case single && hours.star():
		return fmt.Sprintf("at minute %d of every hour", ms[0])
	}
	var parts []string
	if !(len(ss) == 1 && ss[0] == 0 && !seconds.star()) {
		parts = append(parts, unitPhrase(seconds, 59, "second"))
	}
	parts = append(parts, unitPhrase(minutes, 59, "minute"))
	if !hours.star() {
		parts = append(parts, hoursPhrase(hs))
	}
	return strings.Join(parts, ", ")
}

// Every so many of the unit, or which of them: every minute, every 15 minutes, at minute 5, at minutes 0, 20 and 40, every minute from
// minute 10 to 20
func unitPhrase(f field, top int, unit string) string {
	if f.star() {
		return "every " + unit
	}
	ns := f.numbers()
	if len(ns) == 1 {
		return fmt.Sprintf("at %s %d", unit, ns[0])
	}
	if step, ok := stepOf(ns); ok {
		switch {
		case step == 1:
			return fmt.Sprintf("every %s from %s %d to %d", unit, unit, ns[0], ns[len(ns)-1])
		case ns[len(ns)-1]+step > top && ns[0] < step && ns[0] == 0:
			return fmt.Sprintf("every %d %ss", step, unit)
		case ns[len(ns)-1]+step > top && ns[0] < step:
			return fmt.Sprintf("every %d %ss from %s %d", step, unit, unit, ns[0])
		}
	}
	words := make([]string, len(ns))
	for i, n := range ns {
		words[i] = strconv.Itoa(n)
	}
	return "at " + unit + "s " + strs.And(words)
}

// The hours the times fall in: during one hour, from one to another, every so many hours, or the hours listed
func hoursPhrase(hs []int) string {
	if step, ok := stepOf(hs); ok {
		switch {
		case step == 1:
			return fmt.Sprintf("from %02d:00 to %02d:59", hs[0], hs[len(hs)-1])
		case hs[0] == 0 && hs[len(hs)-1]+step > 23:
			return fmt.Sprintf("every %d hours", step)
		}
	}
	words := make([]string, len(hs))
	for i, h := range hs {
		words[i] = fmt.Sprintf("%02d:00", h)
	}
	return "during the " + strs.And(words) + agree(len(hs), " hour", " hours")
}

// The days: of the month, of the week, or either when both are given. Every day when neither is
func (e *Expr) days() string {
	dom, dow := e.domPhrase(), e.dowPhrase()
	switch {
	case dom != "" && dow != "":
		return dom + " or " + dow
	case dom != "":
		return dom
	case dow != "":
		return dow
	}
	return "every day"
}

// The days of the month: the weekday nearest one, the last, one, a run or a list. Empty for every day
func (e *Expr) domPhrase() string {
	f := e.fields[dayField]
	if len(e.nearest) > 0 {
		return fmt.Sprintf("on the weekday nearest day %d of the month", e.nearest[0])
	}
	if f.star() {
		return ""
	}
	ns := f.numbers()
	switch {
	case len(ns) == 0:
		return "on the last day of the month"
	case len(ns) == 1 && !f.hasLast():
		return fmt.Sprintf("on day %d of the month", ns[0])
	case f.hasLast():
		return "on days " + run(ns, strconv.Itoa) + " and the last day of the month"
	}
	return "on days " + run(ns, strconv.Itoa) + " of the month"
}

// The days of the week: by which of the month, a run or a list. Empty for every day
func (e *Expr) dowPhrase() string {
	if len(e.nthOrder) > 0 {
		var words []string
		for _, day := range e.nthOrder {
			for _, which := range e.nth[day] {
				words = append(words, "the "+whichWords[which]+" "+dayWords[day])
			}
		}
		return "on " + strs.And(words) + " of the month"
	}
	f := e.fields[dowField]
	if f.star() {
		return ""
	}
	return "on " + run(f.numbers(), func(n int) string { return dayWords[n] })
}

// The numbers as words, a run of three or more said from its first to its last
func run(ns []int, word func(int) string) string {
	if step, ok := stepOf(ns); ok && step == 1 && len(ns) >= 3 {
		return word(ns[0]) + " to " + word(ns[len(ns)-1])
	}
	words := make([]string, len(ns))
	for i, n := range ns {
		words[i] = word(n)
	}
	return strs.And(words)
}

// The step between rising numbers that are evenly spaced, false for fewer than two or uneven ones
func stepOf(ns []int) (int, bool) {
	if len(ns) < 2 {
		return 0, false
	}
	step := ns[1] - ns[0]
	for i := 2; i < len(ns); i++ {
		if ns[i]-ns[i-1] != step {
			return 0, false
		}
	}
	return step, step > 0
}

// A time of day, its seconds when there are any
func clockText(hour, minute, second int) string {
	if second != 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hour, minute, second)
	}
	return fmt.Sprintf("%02d:%02d", hour, minute)
}
