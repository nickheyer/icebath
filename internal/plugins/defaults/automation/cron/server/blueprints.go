package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func timeSlot(value string) runner.Slot {
	return runner.Slot{Name: "time", Kind: runner.SlotTime, Label: "Time", Default: value, Help: "24-hour time, such as 08:00."}
}

var (
	clock24 = compiled(`^([01]?\d|2[0-3]):([0-5]\d)$`)
	slotRe  = compiled(`\{([a-z_]+)\}`)
)

// blueprint returns the blueprint matching key.
func blueprint(blueprints []runner.Blueprint, key string) (runner.Blueprint, error) {
	for _, b := range blueprints {
		if b.Key == key {
			return b, nil
		}
	}
	return runner.Blueprint{}, fmt.Errorf("Blueprint %q not found.", key)
}

// values validates slot inputs and applies defaults.
func values(b runner.Blueprint, given map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for _, slot := range b.Slots {
		value := strings.TrimSpace(given[slot.Name])
		if value == "" {
			value = slot.Default
		}
		if value == "" && !slot.Optional {
			return nil, fmt.Errorf("%s is required.", slot.Label)
		}
		switch slot.Kind {
		case runner.SlotTime:
			if !clock24().MatchString(value) {
				return nil, fmt.Errorf("%s is not a valid 24-hour time (for example, 08:00).", value)
			}
		case runner.SlotDays:
			if days(value) == "" {
				return nil, fmt.Errorf("%s must be everyday, weekdays, weekends, or a day of the week.", value)
			}
		case runner.SlotChoice:
			if slot.Strict && len(slot.Options) > 0 && !slices.Contains(slot.Options, value) {
				return nil, fmt.Errorf("%s must be one of %s.", value, strings.Join(slot.Options, ", "))
			}
		}
		out[slot.Name] = value
	}
	return out, nil
}

// fill renders the blueprint schedule and prompt using the provided slot values.
func fill(b runner.Blueprint, given map[string]string) (string, string, error) {
	vals, err := values(b, given)
	if err != nil {
		return "", "", err
	}
	if t, ok := vals["time"]; ok {
		m := clock24().FindStringSubmatch(t)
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
		return slotRe().ReplaceAllStringFunc(template, func(slot string) string {
			if v, ok := vals[strings.Trim(slot, "{}")]; ok {
				return v
			}
			return slot
		})
	}
	schedule := replace(b.Schedule)
	if _, err := ParseExpr(schedule, ""); err != nil {
		return "", "", fmt.Errorf("Invalid rendered schedule %q: %w", schedule, err)
	}
	return schedule, replace(b.Prompt), nil
}

// days converts a day keyword or weekday name into a cron day-of-week field, or returns empty if unrecognized.
func days(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if dow, ok := dayspecs()[value]; ok {
		return dow
	}
	if day, ok := weekdays()[value]; ok {
		return strconv.Itoa(day)
	}
	return ""
}

// categoryOrder ranks built-in blueprint categories before custom plugin categories and the catch-all general section.
var categoryOrder = []string{"daily", "weekly", "email", "monitoring", "engineering", "reporting", "business", "personal"}

// rank returns the sort bucket and normalized category name for a blueprint, placing built-in categories first, custom categories next,
// and general last.
func rank(category string) (int, string) {
	cat := strings.ToLower(cmp.Or(strings.TrimSpace(category), "general"))
	if cat == "general" {
		return len(categoryOrder) + 1, cat
	}
	if idx := slices.Index(categoryOrder, cat); idx >= 0 {
		return idx, cat
	}
	return len(categoryOrder), cat
}

// Catalog returns every blueprint offered for cfg, built in and from plugins, grouped contiguously by category.
func (s *Scheduler) Catalog(cfg *config.Config) []runner.Blueprint {
	list := slices.Clone(s.host.Blueprints(cfg))
	for i := range list {
		list[i].Category = cmp.Or(strings.TrimSpace(list[i].Category), "general")
	}
	slices.SortStableFunc(list, func(a, b runner.Blueprint) int {
		ra, ca := rank(a.Category)
		rb, cb := rank(b.Category)
		if ra != rb {
			return cmp.Compare(ra, rb)
		}
		return cmp.Compare(ca, cb)
	})
	return list
}

// Instantiate creates a job from the blueprint key filled with values. An empty name uses the blueprint's title, and an empty deliver the
// blueprint's target, else origin, so a job set up without a target still reports back: origin reaches the chat the job was set up from,
// or icebath's notices when there is none, and local keeps results in the job's outputs only. author, when set, is the chat user who
// created it from the chat app whose tool surface is place, whose limits the job keeps (Job.Author).
func (s *Scheduler) Instantiate(ctx context.Context, cfg *config.Config, key string, given map[string]string, deliver, name string,
	origin *runner.Origin, author *tools.Author, place string) (*Job, error) {
	b, err := blueprint(s.host.Blueprints(cfg), key)
	if err != nil {
		return nil, err
	}
	schedule, prompt, err := fill(b, given)
	if err != nil {
		return nil, err
	}
	name, deliver = strs.Filled(name, b.Title), strs.Filled(deliver, b.Deliver, runner.FromOrigin)
	loaded := slices.Clone(b.Skills)
	return s.Create(ctx, cfg, Spec{Name: &name, Prompt: &prompt, Schedule: &schedule, Skills: &loaded, Deliver: &deliver, Origin: origin,
		Author: author, Place: place, FromSuggestion: "blueprint:" + b.Key})
}

// MatchBlueprint resolves a typed blueprint name forgivingly, because chat users type names rather than pick them: an exact key first,
// then a key prefix (also the bare key of a plugin's "plugin:key") or a title word prefix, then a substring of the key, title or
// description, then the closest keys by spelling. It returns the blueprint when exactly one matches, or the candidates when several do.
func MatchBlueprint(catalog []runner.Blueprint, query string) (*runner.Blueprint, []runner.Blueprint) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil, nil
	}
	for i, b := range catalog {
		if strings.ToLower(b.Key) == q {
			return &catalog[i], nil
		}
	}
	keys := func(b runner.Blueprint) []string {
		key := strings.ToLower(b.Key)
		_, bare, _ := strings.Cut(key, ":")
		return []string{key, strs.Filled(bare, key)}
	}
	passes := []func(b runner.Blueprint) bool{
		func(b runner.Blueprint) bool {
			return slices.ContainsFunc(keys(b), func(key string) bool { return strings.HasPrefix(key, q) }) ||
				slices.ContainsFunc(strings.Fields(strings.ToLower(b.Title)), func(word string) bool { return strings.HasPrefix(word, q) })
		},
		func(b runner.Blueprint) bool {
			return strings.Contains(strings.ToLower(b.Key), q) || strings.Contains(strings.ToLower(b.Title), q) ||
				strings.Contains(strings.ToLower(b.Description), q)
		},
	}
	for _, pass := range passes {
		var found []runner.Blueprint
		for _, b := range catalog {
			if pass(b) {
				found = append(found, b)
			}
		}
		switch len(found) {
		case 0:
			continue
		case 1:
			return &found[0], nil
		}
		return nil, found
	}
	near := Closest(catalog, q, 3, 0.6)
	if len(near) == 1 {
		return &near[0], nil
	}
	return nil, near
}

// Closest returns up to n blueprints whose keys are spelled most like query, best first, keeping only those at least cutoff similar.
func Closest(catalog []runner.Blueprint, query string, n int, cutoff float64) []runner.Blueprint {
	type scored struct {
		b     runner.Blueprint
		ratio float64
	}
	var hits []scored
	for _, b := range catalog {
		if ratio := similarity(strings.ToLower(query), strings.ToLower(b.Key)); ratio >= cutoff {
			hits = append(hits, scored{b: b, ratio: ratio})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(b.ratio, a.ratio) })
	var out []runner.Blueprint
	for _, hit := range hits[:min(len(hits), n)] {
		out = append(out, hit.b)
	}
	return out
}

// similarity returns how alike a and b are from 0 to 1: twice the characters in their recursively longest common blocks over their
// combined length.
func similarity(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra)+len(rb) == 0 {
		return 1
	}
	return 2 * float64(matched(ra, rb)) / float64(len(ra)+len(rb))
}

// matched counts the characters in the longest common block of a and b plus, recursively, those on either side of it.
func matched(a, b []rune) int {
	at, bt, size := 0, 0, 0
	for i := range a {
		for j := range b {
			k := 0
			for i+k < len(a) && j+k < len(b) && a[i+k] == b[j+k] {
				k++
			}
			if k > size {
				at, bt, size = i, j, k
			}
		}
	}
	if size == 0 {
		return 0
	}
	return size + matched(a[:at], b[:bt]) + matched(a[at+size:], b[bt+size:])
}

// BlueprintMeaning describes when a blueprint runs with its default values, such as "Every day at 08:00.".
func BlueprintMeaning(cfg *config.Config, b runner.Blueprint) string {
	schedule, _, err := fill(b, nil)
	if err != nil {
		return "On a schedule you choose."
	}
	parsed, err := ParseSchedule(schedule, time.Now().In(zone(cfg)))
	if err != nil {
		return "On a schedule you choose."
	}
	parsed.Hash = b.Key
	return Explain(parsed, zone(cfg), 0).Meaning
}

// BlueprintSeed is the request the agent acts on to set a blueprint up conversationally: it asks for each slot one at a time, offering
// defaults, then creates the job with the cronjob tool from the schedule template and the prompt with the answers filled in.
func BlueprintSeed(b runner.Blueprint) string {
	lines := []string{fmt.Sprintf("Set up the %q automation for me (automation blueprint %q). %s", b.Title, b.Key, b.Description), "",
		"Ask me for each of these, one at a time, offering the default in brackets if I don't have a preference:"}
	for _, slot := range b.Slots {
		line := "- " + slot.Label + " (" + slot.Name + ")"
		options := slot.Options
		if slot.Kind == runner.SlotDays {
			options = dayChoices()
		}
		if len(options) > 0 {
			line += ", one of: " + strings.Join(options, ", ")
		}
		if slot.Default != "" {
			line += " [default: " + slot.Default + "]"
		}
		if slot.Optional {
			line += " (optional)"
		}
		if slot.Help != "" {
			line += ". " + strs.Full(slot.Help)
		}
		lines = append(lines, line)
	}
	create := fmt.Sprintf("Once you have my answers, create the job with the cronjob tool, action create. Build the schedule as a cron "+
		"expression from this template: `%s` (fill {minute} and {hour} from the chosen 24-hour time, {dow} from the day choice where "+
		"everyday is *, weekdays is 1-5, weekends is 0,6 and a day name is its number from sunday 0 to saturday 6, and {interval_min} "+
		"from any interval). Use this exact prompt for the job, putting my answers in place of any {slot} placeholders: %q.",
		b.Schedule, b.Prompt)
	if len(b.Skills) > 0 {
		create += " Include skills " + strings.Join(b.Skills, ", ") + " in the create call."
	}
	if b.Deliver != "" {
		create += " Deliver it to " + b.Deliver + "."
	}
	return strings.Join(append(lines, "", create+" Confirm the schedule and what it will do before you create it."), "\n")
}

// Ask queues text as the next user message in session, showing display in its transcript, so the agent acts on it.
func (s *Scheduler) Ask(ctx context.Context, session, text, display string) error {
	return s.skills.Submit(ctx, session, text, display)
}
