package server

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/runner"
)

func timeSlot(value string) runner.Slot {
	return runner.Slot{Name: "time", Kind: runner.SlotTime, Label: "Time", Default: value, Help: "On a 24 hour clock, such as 08:00."}
}

var (
	clock24 = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)$`)
	slotRe  = regexp.MustCompile(`\{([a-z_]+)\}`)
)

// The blueprint of the key among those given
func blueprint(blueprints []runner.Blueprint, key string) (runner.Blueprint, error) {
	for _, b := range blueprints {
		if b.Key == key {
			return b, nil
		}
	}
	return runner.Blueprint{}, fmt.Errorf("There is no blueprint %s.", key)
}

// The values of the slots, each one given or its default, refused when one is not fit for its slot
func values(b runner.Blueprint, given map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, slot := range b.Slots {
		value := strings.TrimSpace(given[slot.Name])
		if value == "" {
			value = slot.Default
		}
		if value == "" && !slot.Optional {
			return nil, fmt.Errorf("%s needs a value.", slot.Label)
		}
		switch slot.Kind {
		case runner.SlotTime:
			if !clock24.MatchString(value) {
				return nil, fmt.Errorf("%s is not a time. Write it on a 24 hour clock, such as 08:00.", value)
			}
		case runner.SlotDays:
			if days(value) == "" {
				return nil, fmt.Errorf("%s is not everyday, weekdays, weekends or a day of the week.", value)
			}
		case runner.SlotChoice:
			if slot.Strict && len(slot.Options) > 0 && !slices.Contains(slot.Options, value) {
				return nil, fmt.Errorf("%s is not one of %s.", value, strings.Join(slot.Options, ", "))
			}
		}
		out[slot.Name] = value
	}
	return out, nil
}

// Schedule and prompt of the blueprint with the values in its slots
func fill(b runner.Blueprint, given map[string]string) (string, string, error) {
	vals, err := values(b, given)
	if err != nil {
		return "", "", err
	}
	if t, ok := vals["time"]; ok {
		m := clock24.FindStringSubmatch(t)
		hour, _ := strconv.Atoi(m[1])
		minute, _ := strconv.Atoi(m[2])
		vals["hour"], vals["minute"] = strconv.Itoa(hour), strconv.Itoa(minute)
	}
	if recurrence, ok := vals["recurrence"]; ok {
		vals["dow"] = days(recurrence)
	} else if day, ok := vals["day"]; ok {
		vals["dow"] = days(day)
	}
	replace := func(template string) string {
		return slotRe.ReplaceAllStringFunc(template, func(slot string) string {
			if v, ok := vals[strings.Trim(slot, "{}")]; ok {
				return v
			}
			return slot
		})
	}
	schedule := replace(b.Schedule)
	if _, err := ParseExpr(schedule, ""); err != nil {
		return "", "", fmt.Errorf("The values make the schedule %s, which can't run: %w", schedule, err)
	}
	return schedule, replace(b.Prompt), nil
}

// Day of the week field of the days named: everyday, weekdays, weekends or one day; empty for none of those
func days(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if dow, ok := dayspecs[value]; ok {
		return dow
	}
	if day, ok := weekdays[value]; ok {
		return strconv.Itoa(day)
	}
	return ""
}
