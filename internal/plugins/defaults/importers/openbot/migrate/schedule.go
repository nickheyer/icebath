package migrate

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
)

// Matches bare N/S cron fields, which fire once at N in OpenBot rather than every S steps. It is compiled on first use.
var bareStep = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d+/\d+$`) })

// Weekday cron range (Monday through Friday).
const weekdays = "1-5"

// whole parses integers, booleans (1/0), truncated floats, or numeric strings as int64.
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

// clock converts an HH:MM string into cron minute and hour fields.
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

// mod returns the non-negative remainder of a divided by b.
func mod(a, b int64) int64 {
	r := a % b
	if r != 0 && (r < 0) != (b < 0) {
		r += b
	}
	return r
}

// cron translates an OpenBot schedule JSON object into a cron, interval, or RFC3339 schedule string.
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
		bare := bareStep()
		for _, field := range strings.Fields(expression) {
			if bare.MatchString(field) {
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

// interval converts an OpenBot interval schedule to phase-aligned cron when possible, otherwise to an "every N<unit>" string.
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

// numbers formats a JSON slice of integers into a comma-separated string.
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

// advanced converts an OpenBot advanced schedule (months, days rule, times rule) into a 5-field cron expression.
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
