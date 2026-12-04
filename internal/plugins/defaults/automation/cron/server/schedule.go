package server

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	clockRe     = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))?(am|pm)?$`)
	cronFieldRe = regexp.MustCompile(`^[A-Za-z\d*?#\-,/()]+$`)
	// How the minute field of a cron expression starts: a number, *, or H or R
	minuteRe  = regexp.MustCompile(`^(\*|\d|[HhRr](\(|/|,|$))`)
	isoDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
	// Names people write each day of the week with, whole first, from Sunday as cron numbers them
	dayNames = [7][]string{{"sunday", "sun"}, {"monday", "mon"}, {"tuesday", "tue", "tues"}, {"wednesday", "wed", "weds"},
		{"thursday", "thu", "thur", "thurs"}, {"friday", "fri"}, {"saturday", "sat"}}
	// Days of the week by every name of them
	weekdays = func() map[string]int {
		out := map[string]int{}
		for day, names := range dayNames {
			for _, name := range names {
				out[name] = day
			}
		}
		return out
	}()
	// Day of the week field of the words for several days
	dayspecs = map[string]string{"day": "*", "daily": "*", "everyday": "*", "weekday": "1-5", "weekdays": "1-5", "weekend": "0,6",
		"weekends": "0,6"}
	// What a slot of days offers to pick from: the words for several days, then each day by its whole name
	dayChoices = func() []string {
		out := []string{"everyday", "weekdays", "weekends"}
		for _, names := range dayNames {
			out = append(out, names[0])
		}
		return out
	}()
)

// Shortest time between two runs of a job, the finest a schedule reads
const shortest = time.Minute

// Hour and minute of 9am, 9:30pm, 21:00, a bare hour, noon or midnight
func parseClock(text string) (int, int, bool) {
	t := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(text)), " ", "")
	switch t {
	case "noon", "midday":
		return 12, 0, true
	case "midnight":
		return 0, 0, true
	}
	m := clockRe.FindStringSubmatch(t)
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

// Cron expression of a day phrase and a time, such as weekdays at 9am or monday and friday 17:30, false for another phrase
func naturalCron(rest string) (string, bool) {
	tokens := strings.Fields(strings.ReplaceAll(strings.ToLower(rest), ",", " "))
	if len(tokens) == 0 {
		return "", false
	}
	dow, ok := dayspecs[tokens[0]]
	idx := 1
	if !ok {
		var days []string
		idx = len(tokens)
		for i, tok := range tokens {
			if tok == "and" {
				continue
			}
			day, known := weekdays[tok]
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

// What the user may type as a schedule, for the help of a field and the refusal of one not understood
const ScheduleHelp = "Write it every so often, such as every 30m or every 2h. Or on days at a time, such as weekdays at 9am or monday " +
	"17:30. Or as a cron expression, such as 0 9 * * *, 0 9 15W * * for the weekday nearest the 15th, 0 9 * * fri#2 for the second " +
	"Friday, H 9 * * * for a minute of 9 o'clock that stays with the job, or with seconds and a year after the five fields. Or once after " +
	"a while, such as in 30m, or once at a time, such as 2026-02-03T14:00."

// Length of time between runs as a schedule takes it, refused below the shortest
func every(text string) (time.Duration, error) {
	length, ok := runner.Interval(text)
	switch {
	case !ok:
		return 0, fmt.Errorf("%q is not a length of time. Write one such as 30m, 2h or 1d.", strings.TrimSpace(text))
	case length < shortest:
		return 0, fmt.Errorf("A job runs at most once a minute, so %s is too short.", strings.TrimSpace(text))
	}
	return length.Truncate(time.Minute), nil
}

// The schedule a user typed, read in the zone of now for times without one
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
	// An alias such as @daily, and an expression of 5 to 7 fields, read as alpha reads them (cron/crontab)
	if strings.HasPrefix(lower, "@") && !strings.Contains(lower, " ") {
		if _, err := ParseExpr(lower, ""); err != nil {
			return Schedule{}, err
		}
		return Schedule{Kind: KindCron, Expr: lower, Display: lower}, nil
	}
	if parts := strings.Fields(text); len(parts) >= 5 && len(parts) <= 7 && minuteRe.MatchString(parts[0]) &&
		!slices.ContainsFunc(parts, func(p string) bool { return !cronFieldRe.MatchString(p) }) {
		if _, err := ParseExpr(text, ""); err != nil {
			return Schedule{}, err
		}
		return Schedule{Kind: KindCron, Expr: strings.Join(parts, " "), Display: strings.Join(parts, " ")}, nil
	}
	if isoDateRe.MatchString(text) {
		at, err := parseTime(text, now.Location())
		if err != nil {
			return Schedule{}, fmt.Errorf("%q is not a time icebath can read. Write it such as 2026-02-03T14:00.", text)
		}
		return Schedule{Kind: KindOnce, RunAt: at, Display: "once at " + at.Format("2006-01-02 15:04")}, nil
	}
	if after, ok := strings.CutPrefix(lower, "in "); ok {
		length, ok := runner.Interval(after)
		if !ok {
			return Schedule{}, fmt.Errorf("%q after in is not a length of time. Write it such as in 30m or in 2h.", strings.TrimSpace(after))
		}
		return Schedule{Kind: KindOnce, RunAt: now.Add(length), Display: "once in " + strs.Span(length)}, nil
	}
	if length, err := every(text); err == nil {
		return interval(length), nil
	}
	return Schedule{}, fmt.Errorf("icebath can't read the schedule %q. %s", text, ScheduleHelp)
}

func interval(length time.Duration) Schedule {
	return Schedule{Kind: KindInterval, Every: length, Display: "every " + strs.Span(length)}
}

// The schedule as text its reader takes back as the same schedule, for what sets a job's schedule back: the moment of one that runs once,
// the length of an interval, and for a cron expression what the user wrote where that still reads as it, otherwise the expression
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

// Time of an ISO text, in the zone given when it names none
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

// When the schedule runs next after the last run, or after now when it has not run: zero for a schedule with no more runs. A cron
// expression is read in the zone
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

// Time between two runs of a recurring schedule, zero for one that is not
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

// How late a run may still start: what the job says, otherwise what the profile says, otherwise half its cadence held between two minutes
// and two hours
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
