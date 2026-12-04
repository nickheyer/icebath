package migrate

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/migrate"
)

// A field of cron of the form N/S with no range, which fires at N alone in OpenBot but at every step from N elsewhere
var bareStep = regexp.MustCompile(`^\d+/\d+$`)

// Days of a working week, as cron names them
const weekdays = "1-5"

// Reads a value as a whole number: an integer, true or false as 1 or 0, a number cut toward zero or text of a whole number. false for
// anything else
func whole(value any) (int64, bool) {
	switch v := value.(type) {
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > math.MaxInt64/2 {
			return 0, false
		}
		return int64(v), true
	case int64:
		return v, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// Minute and hour fields of cron of a clock time HH:MM
func clock(value any) (string, bool) {
	hour, minute, ok := strings.Cut(migrate.Text(value), ":")
	if !ok {
		return "", false
	}
	h, ok1 := whole(hour)
	m, ok2 := whole(minute)
	if !ok1 || !ok2 {
		return "", false
	}
	return fmt.Sprintf("%d %d", m, h), true
}

// Remainder that takes the sign of the divisor
func mod(a, b int64) int64 {
	r := a % b
	if r != 0 && (r < 0) != (b < 0) {
		r += b
	}
	return r
}

// The schedule of a scheduled job firing when an OpenBot schedule fires, in the zone given, and whether one fits. Hourly, daily, weekdays,
// weekly and monthly as cron. An interval on the phase of its anchor when its step divides the hour or the day, otherwise every that span
// from the import. Custom as its expression unless a bare step would fire more often than in OpenBot. Once at its time in the zone;
// advanced as months, a rule of days and a rule of times. The zone of an interval is UTC, as its anchor is
func cron(schedule map[string]any, zone string) (string, bool) {
	location, err := time.LoadLocation(zone)
	if err != nil || zone == "" {
		location = time.UTC
	}
	switch kind := migrate.Text(schedule["kind"]); kind {
	case "hourly":
		minute, ok := whole(schedule["minute"])
		if !ok {
			return "", false
		}
		return fmt.Sprintf("%d * * * *", minute), true
	case "daily", "weekdays", "weekly", "monthly":
		at, ok := clock(schedule["time"])
		if !ok {
			return "", false
		}
		switch kind {
		case "daily":
			return at + " * * *", true
		case "weekdays":
			return at + " * * " + weekdays, true
		case "weekly":
			day, ok := whole(schedule["weekday"])
			if !ok {
				return "", false
			}
			return fmt.Sprintf("%s * * %d", at, day), true
		}
		day, ok := whole(schedule["day"])
		if !ok {
			return "", false
		}
		return fmt.Sprintf("%s %d * *", at, day), true
	case "interval":
		return interval(schedule)
	case "custom":
		expression := migrate.Text(schedule["expression"])
		if expression == "" {
			return "", false
		}
		for _, field := range strings.Fields(expression) {
			if bareStep.MatchString(field) {
				return "", false
			}
		}
		return expression, true
	case "once":
		day, at := migrate.Text(schedule["date"]), migrate.Text(schedule["time"])
		if day == "" || at == "" {
			return "", false
		}
		for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04"} {
			if wall, err := time.ParseInLocation(layout, day+"T"+at, location); err == nil {
				return wall.Format(time.RFC3339), true
			}
		}
		return "", false
	case "advanced":
		return advanced(schedule)
	}
	return "", false
}

// Turns an interval of OpenBot into cron on the phase of its anchor, otherwise into every that span
func interval(schedule map[string]any) (string, bool) {
	amount, ok := whole(schedule["amount"])
	unit := migrate.Text(schedule["unit"])
	if !ok || amount <= 0 || unit == "" {
		return "", false
	}
	anchor, err := time.Parse(time.RFC3339, strings.ReplaceAll(migrate.Text(schedule["anchorAt"]), "Z", "+00:00"))
	if err != nil {
		return "", false
	}
	anchor = anchor.UTC()
	switch {
	case unit == "minutes" && 60%amount == 0:
		if amount > 1 {
			return fmt.Sprintf("%d-59/%d * * * *", mod(int64(anchor.Minute()), amount), amount), true
		}
		return "* * * * *", true
	case unit == "hours" && 24%amount == 0:
		return fmt.Sprintf("%d %d-23/%d * * *", anchor.Minute(), mod(int64(anchor.Hour()), amount), amount), true
	case unit == "days" && amount == 1:
		return fmt.Sprintf("%d %d * * *", anchor.Minute(), anchor.Hour()), true
	}
	return fmt.Sprintf("every %d%s", amount, unit[:1]), true
}

// A list of whole numbers joined with commas, false when one is not whole
func numbers(value any) (string, bool) {
	list, ok := value.([]any)
	if !ok {
		return "", false
	}
	parts := make([]string, len(list))
	for i, item := range list {
		n, ok := whole(item)
		if !ok {
			return "", false
		}
		parts[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(parts, ","), true
}

// Months, a rule of days and a rule of times of an advanced schedule as one cron expression
func advanced(schedule map[string]any) (string, bool) {
	months, ok := numbers(schedule["months"])
	if !ok {
		return "", false
	}
	if months == "1,2,3,4,5,6,7,8,9,10,11,12" {
		months = "*"
	}
	days, ok1 := schedule["days"].(map[string]any)
	times, ok2 := schedule["time"].(map[string]any)
	if !ok1 || !ok2 {
		return "", false
	}
	listed := ""
	if raw, ok := days["days"]; ok {
		if listed, ok = numbers(raw); !ok {
			return "", false
		}
	}
	var dom, dow string
	switch migrate.Text(days["kind"]) {
	case "every-day":
		dom, dow = "*", "*"
	case "days-of-week":
		dom, dow = "*", listed
	case "days-of-month":
		dom, dow = listed, "*"
	default:
		return "", false
	}
	var at string
	switch migrate.Text(times["kind"]) {
	case "":
		return "", false
	case "at-time":
		c, ok := clock(times["time"])
		if !ok {
			return "", false
		}
		at = c
	default:
		amount, ok := whole(times["amount"])
		if !ok || migrate.Text(times["unit"]) == "" {
			return "", false
		}
		if migrate.Text(times["unit"]) == "minutes" {
			at = fmt.Sprintf("*/%d *", amount)
		} else {
			at = fmt.Sprintf("0 */%d", amount)
		}
	}
	return fmt.Sprintf("%s %s %s %s", at, dom, months, dow), true
}
