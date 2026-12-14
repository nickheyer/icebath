// Package clock provides a suspend-aware monotonic clock for deadlines and an ISO 8601 timestamp parser.
package clock

import (
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

// start records package load time for fallback monotonic calculations.
var start = time.Now()

var (
	// ahead tracks the last observed offset between the suspend-aware clock and time.Since(start).
	ahead atomic.Int64
	// refused records whether the OS suspend-aware clock failed so reads fall back to monotonic time.
	refused atomic.Bool
)

// Deadline returns elapsed duration since an unspecified epoch, including system sleep time where supported
// (CLOCK_BOOTTIME on Linux, CLOCK_MONOTONIC on macOS, GetTickCount64 on Windows). Falls back monotonically on error.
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

// layouts lists standard Go timestamp layouts parsed alongside isoformat.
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

// ISO parses an ISO 8601 timestamp following Python's datetime.fromisoformat rules (dates, week dates,
// arbitrary separators, fractional seconds, 24:00, Z or numeric offsets) plus layouts.
// naive specifies the location for timestamps without a zone (nil rejects zoneless timestamps).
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
			if !validZoneTail(text) {
				continue
			}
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

// validZoneTail rejects out-of-range numeric timezone offsets (such as +05:60) that stdlib time.Parse accepts.
func validZoneTail(text string) bool {
	if strings.HasSuffix(text, "Z") {
		return true
	}
	i := strings.LastIndexAny(text, "+-")
	if i < 10 {
		return false
	}
	rest := text[i+1:]
	if n := len(rest); n == 0 || n == 1 || n == 3 {
		return false
	}
	o, ok := hms(rest)
	if !ok || o[0] > 23 || o[1] > 59 || o[2] > 59 {
		return false
	}
	return time.Duration(o[0])*time.Hour+time.Duration(o[1])*time.Minute+time.Duration(o[2])*time.Second+time.Duration(o[3]) < 24*time.Hour
}

// blank reports whether r is Unicode whitespace or an ASCII information separator (U+001C..U+001F).
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// zone returns UTC for zero or sub-second offsets (unsupported by Go fixed zones), or a fixed zone otherwise.
func zone(offset time.Duration) *time.Location {
	if offset == 0 || offset%time.Second != 0 {
		return time.UTC
	}
	return time.FixedZone("", int(offset/time.Second))
}

// isoformat parses date, time, and UTC offset components in years 1..9999.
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
		// fromisoformat truncates to microseconds, so sub-microsecond fractions on 24:00 do not fail or advance midnight.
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

// separator returns the index dividing date and time components, rejecting incomplete week dates like "2006-W01-".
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

// date parses YYYY-MM-DD, YYYYMMDD, or ISO week dates (YYYY-Www[-d]); callers validate calendar month/day bounds.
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

// weekDate converts an ISO year, week (1..53), and weekday (1=Monday..7=Sunday) to a calendar date.
func weekDate(year, week, weekday int) (int, time.Month, int, bool) {
	if year < 1 || year > 9999 || week < 1 || week > 53 || weekday < 1 || weekday > 7 {
		return 0, 0, 0, false
	}
	// Year has week 53 if Jan 1 is Thursday, or Wednesday in a leap year.
	first := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC).Weekday()
	if week == 53 && first != time.Thursday && (first != time.Wednesday || days(year, time.February) != 29) {
		return 0, 0, 0, false
	}
	// Week 1 is the week containing January 4, starting Monday.
	fourth := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	at := fourth.AddDate(0, 0, (week-1)*7+weekday-1-(int(fourth.Weekday())+6)%7)
	return at.Year(), at.Month(), at.Day(), true
}

// moment parses time-of-day components and optional Z or +/-HH[:MM[:SS[.f]]] offset.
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
	if !ok || o[0] > 23 || o[1] > 59 || o[2] > 59 {
		return none, 0, false, false
	}
	offset := time.Duration(o[0])*time.Hour + time.Duration(o[1])*time.Minute + time.Duration(o[2])*time.Second + time.Duration(o[3])
	if offset >= 24*time.Hour {
		return none, 0, false, false
	}
	if text[cut] == '-' {
		offset = -offset
	}
	return parts, offset, true, true
}

// hms parses HH[:MM[:SS[.f]]] or compact HH[MM[SS[.f]]] into [hour, min, sec, nsec]; callers validate ranges.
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

// number parses n ASCII digits starting at pos.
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

// ascii reports whether all bytes in text are 7-bit ASCII.
func ascii(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] > 0x7f {
			return false
		}
	}
	return true
}

// days returns the number of days in the given month and year.
func days(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
