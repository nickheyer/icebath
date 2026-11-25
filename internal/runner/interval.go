package runner

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	bareNumber = regexp.MustCompile(`^\d+(\.\d+)?$`)
	worded     = regexp.MustCompile(`^(\d+(?:\.\d+)?)?\s*(s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|wk|wks|week|weeks)$`)
	units      = map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}
)

// Length of time a person types for how often or how soon a run goes: a length such as 30s, 5m, 2h or 1h30m, a number and a unit such as
// 1d, 2 hours or 1.5 days, or a unit alone for one of it, such as hour; false for any other text, a bare number or a length of zero or less
func Interval(text string) (time.Duration, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" || bareNumber.MatchString(text) {
		return 0, false
	}
	if length, err := time.ParseDuration(text); err == nil {
		return length, length > 0
	}
	m := worded.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	n := 1.0
	if m[1] != "" {
		parsed, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return 0, false
		}
		n = parsed
	}
	scaled := n * float64(units[m[2][0]])
	if scaled <= 0 || scaled >= math.MaxInt64 {
		return 0, false
	}
	return time.Duration(scaled), true
}
