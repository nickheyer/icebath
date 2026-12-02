package sessions

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// How a filter of sessions reads a moment, said where one is asked for
const MomentHelp = "A time is a number of days, a length such as 30m, 5h, 2d or 1w, or a date such as 2026-07-05 14:30."

var (
	// A length whose unit config.Length does not read: days, weeks, or a unit spelled out
	spelled = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([a-z]+)$`)
	units   = map[string]time.Duration{
		"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
		"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
		"h": time.Hour, "hr": time.Hour, "hrs": time.Hour, "hour": time.Hour, "hours": time.Hour,
		"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
		"w": 7 * 24 * time.Hour, "wk": 7 * 24 * time.Hour, "wks": 7 * 24 * time.Hour, "week": 7 * 24 * time.Hour, "weeks": 7 * 24 * time.Hour,
	}
	// Forms of a date, with or without its time, seconds, fraction of a second and zone; a fraction is read after seconds of any of them
	dates = []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02T15:04Z07:00", "2006-01-02T15:04", "2006-01-02T15",
		"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02 15:04Z07:00", "2006-01-02 15:04", "2006-01-02"}
)

// The moment a filter of sessions names: a number of days or a length back from now, or a date, read in the zone given when it names none
// of its own, such as the person's own zone or UTC; false when the text names none. A length reaching back past the earliest time a session
// can hold comes to that time
func Moment(raw string, now time.Time, zone *time.Location) (time.Time, bool) {
	text := strings.ToLower(strings.TrimSpace(raw))
	if length, ok := config.Length(text, 24*time.Hour); ok && length >= 0 {
		return before(now, float64(length)), true
	}
	if match := spelled.FindStringSubmatch(text); match != nil {
		if unit, ok := units[match[2]]; ok {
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

// The moment the nanoseconds back from now come to, the earliest time a session can hold for a length longer than a duration holds
func before(now time.Time, nanoseconds float64) time.Time {
	if nanoseconds >= float64(1<<63-1) {
		return time.Time{}
	}
	return now.Add(-time.Duration(nanoseconds))
}
