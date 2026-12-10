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

// Interval parses a positive duration string (such as "30s", "1h30m", "1.5 days", or "hour"), rejecting bare numbers and non-positive
// values.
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
