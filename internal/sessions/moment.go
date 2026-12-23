package sessions

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// MomentHelp describes accepted session time filter formats.
const MomentHelp = "Enter a number of days, a duration (such as 30m, 5h, 2d, or 1w), or a date (such as 2026-07-05 14:30)."

var (
	// spelled matches duration strings with units not parsed by config.Length (days, weeks, or full unit words).
	spelled = lazyRegexp(`^(\d+(?:\.\d+)?)\s*([a-z]+)$`)
	// units maps each spelled duration unit to its length.
	units = sync.OnceValue(func() map[string]time.Duration {
		return map[string]time.Duration{
			"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
			"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
			"h": time.Hour, "hr": time.Hour, "hrs": time.Hour, "hour": time.Hour, "hours": time.Hour,
			"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
			"w": 7 * 24 * time.Hour, "wk": 7 * 24 * time.Hour, "wks": 7 * 24 * time.Hour, "week": 7 * 24 * time.Hour, "weeks": 7 * 24 * time.Hour,
		}
	})
	// dates lists accepted date and timestamp layouts.
	dates = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04", "2006-01-02T15",
		"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02 15:04Z07:00", "2006-01-02 15:04", "2006-01-02"}
)

// Moment parses raw as a day count, relative duration before now, or date/timestamp in zone.
// Durations exceeding time.Duration range clamp to the zero time, and invalid inputs return false.
func Moment(raw string, now time.Time, zone *time.Location) (time.Time, bool) {
	text := strings.ToLower(strings.TrimSpace(raw))
	if length, ok := config.Length(text, 24*time.Hour); ok && length >= 0 {
		return before(now, float64(length)), true
	}
	if match := spelled().FindStringSubmatch(text); match != nil {
		if unit, ok := units()[match[2]]; ok {
			n, _ := strconv.ParseFloat(match[1], 64)
			return before(now, n*float64(unit)), true
		}
	}
	date := strings.Replace(strings.TrimSpace(raw), "z", "Z", 1)
	for _, form := range dates {
		if t, err := time.ParseInLocation(form, date, zone); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// before subtracts nanoseconds from now, clamping to the zero time on overflow.
func before(now time.Time, nanoseconds float64) time.Time {
	if nanoseconds >= float64(1<<63-1) {
		return time.Time{}
	}
	return now.Add(-time.Duration(nanoseconds))
}
