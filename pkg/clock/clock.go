// Package clock keeps the time deadlines are measured on, a clock that goes on counting while the computer sleeps, and reads the moment an
// ISO 8601 text names, the one reader of the timestamps vendors and helper programs write
package clock

import (
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// Monotonic reading taken when the package loaded, which the fallback clock counts from
var start = time.Now()

var (
	// How far the system's suspend-counting clock stood ahead of the time since start at its last reading, zero before any
	ahead atomic.Int64
	// Whether the system has no suspend-counting clock or refused a reading of it, after which every reading comes from the monotonic clock
	refused atomic.Bool
)

// Time since an unspecified moment, counting the time the computer slept, for deadlines that must pass during a suspend: CLOCK_BOOTTIME
// on Linux, CLOCK_MONOTONIC on macOS, which keeps counting there while the computer sleeps, the time since boot on Windows, and on every
// other system the monotonic time since the package loaded. Never kept, and never compared with time.Now or another process's reading.
// When the system refuses its clock, readings go on from the last one by the monotonic clock, so they never go back and a deadline set
// before keeps its meaning
func Deadline() time.Duration {
	elapsed := time.Since(start)
	if !refused.Load() {
		if now, ok := counted(); ok {
			ahead.Store(int64(now - elapsed))
			return now
		}
		refused.Store(true)
	}
	return time.Duration(ahead.Load()) + elapsed
}

// The seven Go layouts of the timestamps vendors and helper programs write, read as time.ParseInLocation reads them, and whether each
// names a zone
var layouts = [...]struct {
	layout string
	zoned  bool
}{
	{time.RFC3339Nano, true},
	{"2006-01-02T15:04:05.999999999", false},
	{"2006-01-02 15:04:05.999999999Z07:00", true},
	{"2006-01-02 15:04:05.999999999", false},
	{"2006-01-02T15:04Z07:00", true},
	{"2006-01-02T15:04", false},
	{"2006-01-02", false},
}

// Moment an ISO 8601 text names, read as Python's datetime.fromisoformat reads it: a date 2006-01-02 or 20060102, or a week date
// 2006-W01-1 or 2006W011, a week without its day being its Monday; then, after any one character such as T or a space, a time 15, 15:04,
// 1504, 15:04:05 or 150405, the seconds with a fraction after a point or a comma, read to the nanosecond, and 24:00 as the next day's
// midnight; then Z, or an offset under a day of hours, minutes, seconds and a fraction, as +07, +0700, +07:00 or +07:00:30.5. So a date
// alone, T or a space, fractions, and Z or a numeric offset are all read. Blank space around the text is dropped. Each of the seven
// layouts is read too, as time.ParseInLocation reads it, which also takes an hour of one digit. naive is the location of a time that
// names no zone: time.UTC, or time.Local as Python reads a naive time; nil reads only a time that names its zone. A moment that names its
// zone is in UTC for Z or a zero offset and in a fixed zone of the offset otherwise, UTC again for an offset with a fraction of a second,
// which no Go zone holds. Digits alone are a date in the basic form, so a caller that also takes epoch numbers reads those first. false
// for anything else
func ISO(text string, naive *time.Location) (time.Time, bool) {
	text = strings.TrimFunc(text, blank)
	if wall, offset, zoned, ok := isoformat(text); ok {
		if zoned {
			return wall.Add(-offset).In(zone(offset)), true
		}
		if naive != nil {
			return time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), naive), true
		}
	}
	for _, l := range layouts {
		loc := naive
		if l.zoned {
			loc = time.UTC
		}
		if loc == nil {
			continue
		}
		if at, err := time.ParseInLocation(l.layout, text, loc); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// Whether Python's str.strip drops the character: Unicode white space and the four information separators U+001C to U+001F
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// Location of a moment read with an offset: UTC for a zero offset and for one with a fraction of a second, which no Go zone holds, and a
// fixed zone of the offset otherwise
func zone(offset time.Duration) *time.Location {
	if offset == 0 || offset%time.Second != 0 {
		return time.UTC
	}
	return time.FixedZone("", int(offset/time.Second))
}

// What fromisoformat reads of text: the date and time on the clock of the place the text speaks for, as a UTC time, the offset it names
// and whether it names one. Years run from 1 to 9999, hours to 23 but for 24:00, minutes and seconds to 59
func isoformat(text string) (wall time.Time, offset time.Duration, zoned, ok bool) {
	runes := []rune(text)
	if len(runes) < 7 {
		return time.Time{}, 0, false, false
	}
	cut, ok := separator(runes)
	if !ok {
		return time.Time{}, 0, false, false
	}
	year, month, day, ok := date(string(runes[:min(cut, len(runes))]))
	if !ok {
		return time.Time{}, 0, false, false
	}
	var parts [4]int
	if cut+1 < len(runes) {
		if parts, offset, zoned, ok = moment(string(runes[cut+1:])); !ok {
			return time.Time{}, 0, false, false
		}
	}
	hour, next := parts[0], false
	if hour == 24 {
		// fromisoformat keeps microseconds, so digits of the fraction past the sixth neither refuse 24:00 nor move the midnight
		if parts[1] != 0 || parts[2] != 0 || parts[3] >= 1000 {
			return time.Time{}, 0, false, false
		}
		hour, next, parts[3] = 0, true, 0
	}
	if year < 1 || month < 1 || month > 12 || day < 1 || day > days(year, month) || hour > 23 || parts[1] > 59 || parts[2] > 59 {
		return time.Time{}, 0, false, false
	}
	wall = time.Date(year, month, day, hour, parts[1], parts[2], parts[3], time.UTC)
	if next {
		wall = wall.AddDate(0, 0, 1)
	}
	if wall.Year() > 9999 {
		return time.Time{}, 0, false, false
	}
	return wall, offset, zoned, true
}

// Where fromisoformat cuts the date from the time: after 2006-01-02, 2006-W01-1, 2006-W01 or 20060102, and after 2006W01 or 2006W011 by
// how many digits follow the week. false for 2006-W01- with nothing after it
func separator(runes []rune) (int, bool) {
	n := len(runes)
	if n == 7 {
		return 7, true
	}
	switch {
	case runes[4] == '-' && runes[5] != 'W':
		return 10, true
	case runes[4] == '-':
		if n > 8 && runes[8] == '-' {
			if n == 9 {
				return 0, false
			}
			if n > 10 && runes[10] >= '0' && runes[10] <= '9' {
				return 8, true
			}
			return 10, true
		}
		return 8, true
	case runes[4] != 'W':
		return 8, true
	}
	i := 7
	for i < n && runes[i] >= '0' && runes[i] <= '9' {
		i++
	}
	switch {
	case i < 9:
		return i, true
	case i%2 == 0:
		return 7, true
	}
	return 8, true
}

// Year, month and day of a date as fromisoformat writes it: 2006-01-02 or 20060102, or the ISO week date 2006-W01-1, 2006W011, 2006-W01
// or 2006W01, a week without its day being its Monday. The month and day of a calendar date are the caller's to check
func date(text string) (int, time.Month, int, bool) {
	if n := len(text); n != 7 && n != 8 && n != 10 || !ascii(text) {
		return 0, 0, 0, false
	}
	year, ok := number(text, 0, 4)
	if !ok {
		return 0, 0, 0, false
	}
	dashed := text[4] == '-'
	pos := 4
	if dashed {
		pos++
	}
	if text[pos] == 'W' {
		week, ok := number(text, pos+1, 2)
		if !ok {
			return 0, 0, 0, false
		}
		pos += 3
		weekday := 1
		if pos < len(text) {
			if (text[pos] == '-') != dashed {
				return 0, 0, 0, false
			}
			if dashed {
				pos++
			}
			if weekday, ok = number(text, pos, 1); !ok {
				return 0, 0, 0, false
			}
		}
		return weekDate(year, week, weekday)
	}
	month, ok := number(text, pos, 2)
	if !ok {
		return 0, 0, 0, false
	}
	pos += 2
	if (pos < len(text) && text[pos] == '-') != dashed {
		return 0, 0, 0, false
	}
	if dashed {
		pos++
	}
	day, ok := number(text, pos, 2)
	if !ok {
		return 0, 0, 0, false
	}
	return year, time.Month(month), day, true
}

// Day an ISO week date names, as date.fromisocalendar reads it: years 1 to 9999, weeks 1 to 52 and 53 in a year that has it, days 1 for
// Monday to 7 for Sunday. The day can fall in the year before or after
func weekDate(year, week, weekday int) (int, time.Month, int, bool) {
	if year < 1 || year > 9999 || week < 1 || week > 53 || weekday < 1 || weekday > 7 {
		return 0, 0, 0, false
	}
	// A year has a week 53 when it starts on a Thursday, or on a Wednesday in a leap year
	first := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).Weekday()
	if week == 53 && first != time.Thursday && (first != time.Wednesday || days(year, time.February) != 29) {
		return 0, 0, 0, false
	}
	// Week 1 is the week of January 4, from its Monday
	fourth := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	at := fourth.AddDate(0, 0, (week-1)*7+weekday-1-(int(fourth.Weekday())+6)%7)
	return at.Year(), at.Month(), at.Day(), true
}

// Hours, minutes, seconds and nanoseconds of the time after the separator, the offset of its zone and whether it names one, as
// fromisoformat reads them: a Z only at the end, otherwise an offset after the first - or else the first + of 2, 4, 5 or more characters,
// under a day
func moment(text string) ([4]int, time.Duration, bool, bool) {
	var none [4]int
	if len(text) < 2 || !ascii(text) {
		return none, 0, false, false
	}
	cut := strings.IndexByte(text, '-')
	if cut < 0 {
		cut = strings.IndexByte(text, '+')
	}
	if cut < 0 {
		cut = strings.IndexByte(text, 'Z')
	}
	if cut < 0 {
		parts, ok := hms(text)
		return parts, 0, false, ok
	}
	parts, ok := hms(text[:cut])
	if !ok {
		return none, 0, false, false
	}
	if cut == len(text)-1 && text[cut] == 'Z' {
		return parts, 0, true, true
	}
	rest := text[cut+1:]
	if n := len(rest); n == 0 || n == 1 || n == 3 || text[cut] == 'Z' {
		return none, 0, false, false
	}
	o, ok := hms(rest)
	offset := time.Duration(o[0])*time.Hour + time.Duration(o[1])*time.Minute + time.Duration(o[2])*time.Second + time.Duration(o[3])
	if !ok || offset >= 24*time.Hour {
		return none, 0, false, false
	}
	if text[cut] == '-' {
		offset = -offset
	}
	return parts, offset, true, true
}

// Hours, minutes, seconds and nanoseconds as HH[:MM[:SS[.f]]] or HH[MM[SS[.f]]] write them: colons after the hours or none, a fraction
// after a point or a comma and only after the seconds, its digits past the ninth dropped. Ranges are the caller's to check
func hms(text string) ([4]int, bool) {
	var parts [4]int
	pos, colons := 0, false
	for i := range 3 {
		n, ok := number(text, pos, 2)
		if !ok {
			return parts, false
		}
		parts[i] = n
		pos += 2
		if i == 0 {
			colons = pos < len(text) && text[pos] == ':'
		}
		if pos == len(text) || i == 2 {
			break
		}
		if colons {
			if text[pos] != ':' {
				return parts, false
			}
			pos++
		}
	}
	if pos == len(text) {
		return parts, true
	}
	if text[pos] != '.' && text[pos] != ',' {
		return parts, false
	}
	fraction := text[pos+1:]
	if fraction == "" || strings.TrimLeft(fraction, "0123456789") != "" {
		return parts, false
	}
	digits := min(len(fraction), 9)
	parts[3], _ = number(fraction, 0, digits)
	for range 9 - digits {
		parts[3] *= 10
	}
	return parts, true
}

// Value of the n ASCII digits at pos in text. false when fewer follow pos or one is not a digit
func number(text string, pos, n int) (int, bool) {
	if pos+n > len(text) {
		return 0, false
	}
	value := 0
	for i := pos; i < pos+n; i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
		value = value*10 + int(text[i]-'0')
	}
	return value, true
}

// Whether every byte of text is ASCII, as fromisoformat asks of the date and of the time
func ascii(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] > 0x7f {
			return false
		}
	}
	return true
}

// Days in the month of the year
func days(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
