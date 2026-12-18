package runner

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	bareNumber = lazyRegexp(`^\d+(\.\d+)?$`)
	worded     = lazyRegexp(`^(\d+(?:\.\d+)?)?\s*(s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|wk|wks|week|weeks)$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// unitLength returns the length of the interval unit starting with letter, or 0 when no unit starts with it.
func unitLength(letter byte) time.Duration {
	switch letter {
	case 's':
		return time.Second
	case 'm':
		return time.Minute
	case 'h':
		return time.Hour
	case 'd':
		return 24 * time.Hour
	case 'w':
		return 7 * 24 * time.Hour
	}
	return 0
}

// Interval parses a positive duration string (such as "30s", "1h30m", "1.5 days", or "hour"), rejecting bare numbers and non-positive
// values.
func Interval(text string) (time.Duration, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" || bareNumber().MatchString(text) {
		return 0, false
	}
	if length, err := time.ParseDuration(text); err == nil {
		return length, length > 0
	}
	m := worded().FindStringSubmatch(text)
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
	scaled := n * float64(unitLength(m[2][0]))
	if scaled <= 0 || scaled >= math.MaxInt64 {
		return 0, false
	}
	return time.Duration(scaled), true
}
