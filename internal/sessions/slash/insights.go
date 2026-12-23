package slash

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// insightsUsage is the /insights usage line.
const insightsUsage = "[days] [source] [--days N] [--source name]"

// insightsDays is the default day count for /insights.
const insightsDays = 30

// dashed normalizes em/en dashes that mobile keyboards substitute before option names.
var dashed = lazyRegexp(`[\x{2012}\x{2013}\x{2014}\x{2015}](days|source)\b`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// insightsGuide is the /insights help text.
const insightsGuide = "/insights summarizes recent sessions, messages, tokens, costs by model, " +
	"sources, tools, skills, and busiest times.\n" +
	"/insights 7 covers the last 7 days (default 30), /insights telegram filters by source, and both combine " +
	"as /insights 7 telegram. --days and --source do the same."

// insights runs the /insights slash command and returns a formatted summary report.
func (c commands) insights(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.insighted(ctx, call))
}

func (c commands) insighted(ctx context.Context, call *slash.Call) (string, error) {
	line := dashed().ReplaceAllString(call.Argument, "--$1")
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return insightsGuide, nil
	}
	given, err := slash.Parse("insights", "", insightsUsage, slash.Options{Values: "days source"}, line, words)
	if err != nil {
		return "", err
	}
	days, source := insightsDays, given.Value("source")
	if text := given.Value("days"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n <= 0 {
			return "", given.Wrong("--days requires a positive integer, such as 7.")
		}
		days = n
	}
	for _, word := range given.Words {
		if n, err := strconv.Atoi(word); err == nil && n > 0 {
			days = n
			continue
		}
		if source != "" {
			return "", given.Wrong("Specify at most one source, such as telegram.")
		}
		source = word
	}
	store, err := c.sessions.Current()
	if err != nil {
		return "", err
	}
	cfg := c.config
	if call.Config != nil {
		cfg = call.Config
	}
	report, err := c.sessions.Insights(ctx, store, cfg, days, source)
	if err != nil {
		return "", err
	}
	return reported(report), nil
}

// reported formats an insights.Report for chat display.
func reported(r insights.Report) string {
	scope := "the last " + strs.Count(r.Days, "day")
	if r.Source != "" {
		scope += " (" + placeName(r.Sources, r.Source) + " only)"
	}
	if r.Sessions == 0 {
		return "No sessions found for " + scope + "."
	}
	u := r.Usage
	lines := []string{"**Insights for " + scope + "**", "",
		fmt.Sprintf("**Sessions:** %s | **Messages:** %s | **Tool calls:** %s", strs.Thousands(r.Sessions), strs.Thousands(r.Messages),
			strs.Thousands(r.ToolCalls)),
		fmt.Sprintf("**Tokens:** %s (in %s, out %s, cached %s, reasoning %s)", strs.Thousands(u.Tokens()), strs.Thousands(u.Input),
			strs.Thousands(u.Output), strs.Thousands(u.CacheRead), strs.Thousands(u.Reasoning))}
	if shown := r.Roles.User + r.Roles.Assistant + r.Roles.Tool; r.StoredMessages > shown {
		lines = append(lines, fmt.Sprintf("**Stored messages:** %s (user %s, assistant %s, tool results %s), including rewound and hidden",
			strs.Thousands(r.StoredMessages), strs.Thousands(r.Stored.User), strs.Thousands(r.Stored.Assistant), strs.Thousands(r.Stored.Tool)))
	}
	if r.Finished > 0 {
		lines = append(lines, "**Active time:** about "+strs.Elapsed(r.Active)+" | **Average session:** about "+
			strs.Elapsed(r.Active/time.Duration(r.Finished)))
	}
	if cost := costParts(u); len(cost) > 0 {
		lines = append(lines, "**Cost:** "+strings.Join(cost, " | "))
	}
	if len(r.Models) > 0 {
		lines = append(lines, "", "**Models:**")
		for _, m := range r.Models {
			on := ""
			if m.Provider != "" {
				on = " on " + m.Provider
			}
			lines = append(lines, fmt.Sprintf("- %s%s: %s, %s tokens, %s", m.Model, on, strs.Count(int(m.Sessions), "session"),
				strs.Thousands(m.Tokens()), costWord(m.Usage)))
		}
	}
	if len(r.Sources) > 1 && r.Source == "" {
		lines = append(lines, "", "**Sources:**")
		for _, place := range r.Sources {
			lines = append(lines, fmt.Sprintf("- %s: %s, %s", cmp.Or(place.Title, place.Name), strs.Count(int(place.Count), "session"),
				strs.Count(int(place.Messages), "message")))
		}
	}
	if len(r.Tools) > 0 {
		lines = append(lines, "", "**Tools:**")
		for _, tool := range r.Tools {
			lines = append(lines, fmt.Sprintf("- %s: %s (%.1f%%)", tool.Name, strs.Count(int(tool.Count), "call"), tool.Share))
		}
	}
	if len(r.Results) > 0 {
		lines = append(lines, "", "**Tool results stored:**")
		for _, result := range r.Results {
			lines = append(lines, fmt.Sprintf("- %s: %s (%.1f%%)", result.Name, strs.Count(int(result.Count), "result"), result.Share))
		}
	}
	if used := r.Skills.Used; len(used) > 0 {
		lines = append(lines, "", "**Skills:**")
		for _, skill := range used {
			lines = append(lines, fmt.Sprintf("- %s: %s, %s, last used %s", skill.Name, strs.Count(int(skill.Loads), "load"),
				strs.Count(int(skill.Edits), "change"), skill.Last.Local().Format("Jan 2")))
		}
	}
	if unused := r.Skills.Unused; r.Skills.Read && len(unused) > 0 {
		var names []string
		for _, skill := range unused {
			names = append(names, skill.Name)
		}
		lines = append(lines, "", "**Unused skills:** "+strs.And(names)+".")
	}
	lines = append(lines, "", busiest(r))
	return strings.Join(lines, "\n")
}

// placeName returns the display title for name, falling back to name itself.
func placeName(places []insights.Tally, name string) string {
	for _, place := range places {
		if place.Name == name {
			return cmp.Or(place.Title, place.Name)
		}
	}
	return name
}

// costParts formats the estimated, billed, unpriced, and subscription-covered cost breakdown.
func costParts(u insights.Usage) []string {
	var parts []string
	if u.Cost > 0 {
		parts = append(parts, "about "+strs.Money(u.Cost)+" estimated")
	}
	if u.Actual > 0 {
		parts = append(parts, strs.Money(u.Actual)+" billed")
	}
	if u.Unpriced > 0 {
		parts = append(parts, strs.Count(int(u.Unpriced), "call")+" unpriced, excluded")
	}
	if u.Included > 0 {
		parts = append(parts, strs.Count(int(u.Included), "call")+" included in subscription")
	}
	return parts
}

// costWord returns a concise cost summary for a model row.
func costWord(u insights.Usage) string {
	switch {
	case u.Calls > 0 && u.Unpriced >= u.Calls:
		return "cost unknown"
	case u.Calls > 0 && u.Included >= u.Calls:
		return "included in subscription"
	case u.Unpriced > 0:
		return strs.Money(u.Cost) + " and " + strs.Count(int(u.Unpriced), "call") + " unpriced"
	}
	return strs.Money(u.Cost)
}

// busiest formats the busiest weekday, busiest hour, active days, and longest streak.
func busiest(r insights.Report) string {
	day := slices.Index(r.Weekdays, slices.Max(r.Weekdays))
	hour := slices.Index(r.Hours, slices.Max(r.Hours))
	said := fmt.Sprintf("**Busiest:** %ss (%s), %s (%s)", time.Weekday(day), strs.Count(int(r.Weekdays[day]), "session"),
		time.Date(2000, 1, 1, hour, 0, 0, 0, time.UTC).Format("3PM"), strs.Count(int(r.Hours[hour]), "session"))
	said += "\n**Active days:** " + strconv.Itoa(r.ActiveDays)
	if r.Streak > 1 {
		said += ", best streak: " + strconv.Itoa(r.Streak) + " days"
	}
	return said
}
