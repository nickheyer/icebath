package server

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// compiled returns an accessor that compiles expr on first use and returns the same regexp on every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

var (
	clockRe     = compiled(`^(\d{1,2})(?::(\d{2}))?(am|pm)?$`)
	cronFieldRe = compiled(`^[A-Za-z\d*?#\-,/()]+$`)
	// minuteRe matches a valid cron minute field prefix (digit, *, H, or R).
	minuteRe  = compiled(`^(\*|\d|[HhRr](\(|/|,|$))`)
	isoDateRe = compiled(`^\d{4}-\d{2}-\d{2}`)
	// dayNames lists weekday names and aliases indexed by cron weekday number (0 = Sunday).
	dayNames = [7][]string{{"sunday", "sun"}, {"monday", "mon"}, {"tuesday", "tue", "tues"}, {"wednesday", "wed", "weds"},
		{"thursday", "thu", "thur", "thurs"}, {"friday", "fri"}, {"saturday", "sat"}}
	// weekdays maps weekday names and abbreviations to cron day numbers.
	weekdays = sync.OnceValue(func() map[string]int {
		out := map[string]int{}
		for day, names := range dayNames {
			for _, name := range names {
				out[name] = day
			}
		}
		return out
	})
	// dayspecs maps recurring day keywords to cron day-of-week expressions.
	dayspecs = sync.OnceValue(func() map[string]string {
		return map[string]string{"day": "*", "daily": "*", "everyday": "*", "weekday": "1-5", "weekdays": "1-5", "weekend": "0,6",
			"weekends": "0,6"}
	})
	// dayChoices lists the selectable options for a day-recurrence blueprint slot.
	dayChoices = sync.OnceValue(func() []string {
		out := []string{"everyday", "weekdays", "weekends"}
		for _, names := range dayNames {
			out = append(out, names[0])
		}
		return out
	})
)

// shortest is the minimum interval supported between scheduled job runs.
const shortest = time.Minute

// parseClock parses a clock time such as 9am, 9:30pm, 21:00, noon, or midnight.
func parseClock(text string) (int, int, bool) {
	t := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(text)), " ", "")
	switch t {
	case "noon", "midday":
		return 12, 0, true
	case "midnight":
		return 0, 0, true
	}
	m := clockRe().FindStringSubmatch(t)
	if m == nil {
		return 0, 0, false
	}
	hour, _ := strconv.Atoi(m[1])
	minute := 0
	if m[2] != "" {
		minute, _ = strconv.Atoi(m[2])
	}
	if m[3] != "" {
		if hour < 1 || hour > 12 {
			return 0, 0, false
		}
		hour %= 12
		if m[3] == "pm" {
			hour += 12
		}
	}
	if hour > 23 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

// naturalCron converts a day-and-time phrase (for example, "weekdays at 9am") into a 5-field cron expression.
func naturalCron(rest string) (string, bool) {
	tokens := strings.Fields(strings.ReplaceAll(strings.ToLower(rest), ",", " "))
	if len(tokens) == 0 {
		return "", false
	}
	dow, ok := dayspecs()[tokens[0]]
	idx := 1
	if !ok {
		var days []string
		idx = len(tokens)
		for i, tok := range tokens {
			if tok == "and" {
				continue
			}
			day, known := weekdays()[tok]
			if !known {
				idx = i
				break
			}
			if mapped := strconv.Itoa(day); !slices.Contains(days, mapped) {
				days = append(days, mapped)
			}
		}
		if len(days) == 0 {
			return "", false
		}
		dow = strings.Join(days, ",")
	}
	clock := tokens[idx:]
	if len(clock) > 0 && clock[0] == "at" {
		clock = clock[1:]
	}
	if len(clock) == 0 {
		return "", false
	}
	hour, minute, ok := parseClock(strings.Join(clock, " "))
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d %d * * %s", minute, hour, dow), true
}

// ScheduleHelp describes supported schedule formats for field help and validation errors.
const ScheduleHelp = "Write an interval such as every 30m or every 2h, days and a time such as weekdays at 9am or monday " +
	"17:30, or a cron expression such as 0 9 * * *, 0 9 15W * * (weekday nearest the 15th), 0 9 * * fri#2 (second " +
	"Friday), H 9 * * * (hashed minute per job), or with seconds and a year after the five fields. For a one-time run, " +
	"use a delay like in 30m or a timestamp like 2026-02-03T14:00."

// every parses a repeating interval duration and rejects values shorter than shortest.
func every(text string) (time.Duration, error) {
	length, ok := runner.Interval(text)
	switch {
	case !ok:
		return 0, fmt.Errorf("%q is not a valid duration. Use a value such as 30m, 2h, or 1d.", strings.TrimSpace(text))
	case length < shortest:
		return 0, fmt.Errorf("Jobs run at most once per minute, so %s is too short.", strings.TrimSpace(text))
	}
	return length.Truncate(time.Minute), nil
}

// ParseSchedule parses a schedule string into a Schedule, resolving naive timestamps in now's timezone.
func ParseSchedule(text string, now time.Time) (Schedule, error) {
	text = strings.TrimSpace(text)
	lower := strings.ToLower(text)
	rest, repeating := strings.CutPrefix(lower, "every ")
	rest = strings.TrimSpace(rest)
	if expr, ok := naturalCron(rest); ok {
		if _, err := ParseExpr(expr, ""); err != nil {
			return Schedule{}, err
		}
		return Schedule{Kind: KindCron, Expr: expr, Display: text}, nil
	}
	if repeating {
		length, err := every(rest)
		if err != nil {
			return Schedule{}, err
		}
		return interval(length), nil
	}
	// Handle @aliases and 5- to 7-field cron expressions.
	if strings.HasPrefix(lower, "@") && !strings.Contains(lower, " ") {
		if _, err := ParseExpr(lower, ""); err != nil {
			return Schedule{}, err
		}
		return Schedule{Kind: KindCron, Expr: lower, Display: lower}, nil
	}
	if parts := strings.Fields(text); len(parts) >= 5 && len(parts) <= 7 && minuteRe().MatchString(parts[0]) &&
		!slices.ContainsFunc(parts, func(p string) bool { return !cronFieldRe().MatchString(p) }) {
		if _, err := ParseExpr(text, ""); err != nil {
			return Schedule{}, err
		}
		return Schedule{Kind: KindCron, Expr: strings.Join(parts, " "), Display: strings.Join(parts, " ")}, nil
	}
	if isoDateRe().MatchString(text) {
		at, err := parseTime(text, now.Location())
		if err != nil {
			return Schedule{}, fmt.Errorf("%q is not a valid timestamp. Use a format such as 2026-02-03T14:00.", text)
		}
		return Schedule{Kind: KindOnce, RunAt: at, Display: "once at " + at.Format("2006-01-02 15:04")}, nil
	}
	if after, ok := strings.CutPrefix(lower, "in "); ok {
		length, ok := runner.Interval(after)
		if !ok {
			return Schedule{}, fmt.Errorf("%q after \"in\" is not a valid duration. Use a value such as in 30m or in 2h.", strings.TrimSpace(after))
		}
		return Schedule{Kind: KindOnce, RunAt: now.Add(length), Display: "once in " + strs.Span(length)}, nil
	}
	if length, err := every(text); err == nil {
		return interval(length), nil
	}
	return Schedule{}, fmt.Errorf("Invalid schedule %q. %s", text, ScheduleHelp)
}

func interval(length time.Duration) Schedule {
	return Schedule{Kind: KindInterval, Every: length, Display: "every " + strs.Span(length)}
}

// Typed returns the canonical editable representation of s accepted by ParseSchedule.
func (s Schedule) Typed() string {
	switch s.Kind {
	case KindOnce:
		return s.RunAt.Format(time.RFC3339Nano)
	case KindInterval:
		return "every " + s.Every.String()
	}
	if read, err := ParseSchedule(s.Display, time.Now()); err == nil && read.Kind == KindCron && read.Expr == s.Expr {
		return s.Display
	}
	return s.Expr
}

// parseTime parses an ISO-like date/time string, defaulting naive timestamps to zone.
func parseTime(text string, zone *time.Location) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04Z07:00"} {
		if t, err := time.Parse(layout, text); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05",
		"2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, text, zone); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("not a time")
}

// NextRun computes the next run time for s after last (or now), returning zero when no further runs exist.
func NextRun(s Schedule, last, now time.Time, zone *time.Location, completed int) (time.Time, error) {
	switch s.Kind {
	case KindOnce:
		if completed > 0 {
			return time.Time{}, nil
		}
		return s.RunAt, nil
	case KindInterval:
		base := now
		if !last.IsZero() {
			base = last
		}
		return base.Add(s.Every), nil
	case KindCron:
		e, err := crontab.Parse(s.Expr, cmp.Or(s.Hash, unmade))
		if err != nil {
			return time.Time{}, err
		}
		base := now
		if !last.IsZero() && last.After(now) {
			base = last
		}
		next, err := e.After(base, zone)
		if err != nil {
			return time.Time{}, err
		}
		return next.In(zone), nil
	}
	return time.Time{}, nil
}

// slotsMost bounds the walk that counts missed occurrences: a once-a-minute job stopped for a month stops counting here.
const slotsMost = 1000

// slots counts the occurrences of a recurring schedule from first up to now inclusive, walking the schedule slot by slot. capped reports
// that the count stopped at slotsMost, so it is a floor rather than exact.
func slots(s Schedule, first, now time.Time, zone *time.Location) (count int, capped bool) {
	var expr *crontab.Expr
	if s.Kind == KindCron {
		e, err := crontab.Parse(s.Expr, cmp.Or(s.Hash, unmade))
		if err != nil {
			return 0, false
		}
		expr = e
	}
	for cursor := first; !cursor.IsZero() && !cursor.After(now); {
		if count++; count >= slotsMost {
			return count, true
		}
		var next time.Time
		switch {
		case expr != nil:
			following, err := expr.After(cursor, zone)
			if err != nil {
				return count, false
			}
			next = following
		case s.Kind == KindInterval && s.Every > 0:
			next = cursor.Add(s.Every)
		}
		if !next.After(cursor) {
			break
		}
		cursor = next
	}
	return count, false
}

// cadence returns the approximate period between consecutive runs of a recurring schedule, or zero.
func cadence(s Schedule, zone *time.Location) time.Duration {
	switch s.Kind {
	case KindInterval:
		return s.Every
	case KindCron:
		e, err := crontab.Parse(s.Expr, cmp.Or(s.Hash, unmade))
		if err != nil {
			return 0
		}
		if fires := e.Fires(time.Now(), zone, 2); len(fires) == 2 {
			return fires[1].Sub(fires[0])
		}
	}
	return 0
}

// grace returns the late-start grace period for j, bounded between 2 minutes and 2 hours when derived from cadence.
func grace(j *Job, setting time.Duration, zone *time.Location) time.Duration {
	switch {
	case j.Grace > 0:
		return max(j.Grace, 2*time.Minute)
	case setting > 0:
		return setting
	}
	period := cadence(j.Schedule, zone)
	if period <= 0 {
		return 2 * time.Minute
	}
	return min(max(period/2, 2*time.Minute), 2*time.Hour)
}
