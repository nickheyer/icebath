package slash

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// insightsUsage is the /insights usage line.
const insightsUsage = "[days] [place] [--days N] [--source place]"

// insightsDays is the default day count for /insights.
const insightsDays = 30

// dashed matches the long dash, U+2012 to U+2015, that a phone types instead of two hyphens before an /insights option name.
var dashed = regexp.MustCompile(`[\x{2012}\x{2013}\x{2014}\x{2015}](days|source)\b`)

// insightsGuide is the /insights help text.
const insightsGuide = "/insights summarizes recent sessions: sessions, messages, tokens and cost by model, their " +
	"sources, the tools and skills the agent used, and your busiest times.\n" +
	"/insights 7 covers the last 7 days (30 by default), /insights telegram covers one source, and both combine " +
	"as /insights 7 telegram. --days and --source do the same."

// insights runs /insights in a chat app. It sums up the profile sessions over the last days, limited to one source when a word picks
// that source, as a short report for the session.
func (c commands) insights(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.insighted(ctx, call))
}

func (c commands) insighted(ctx context.Context, call *slash.Call) (string, error) {
	line := dashed.ReplaceAllString(call.Argument, "--$1")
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
			return "", given.Wrong("--days takes a number of days, such as 7.")
		}
		days = n
	}
	for _, word := range given.Words {
		if n, err := strconv.Atoi(word); err == nil && n > 0 {
			days = n
			continue
		}
		if source != "" {
			return "", given.Wrong("Give one source, such as telegram.")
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

// reported formats the report for a session: the session totals with the messages stored beside those shown, the full cost, then the
// models, places, tools, tool results stored and skills used most, the busiest day and hour and the best streak.
func reported(r insights.Report) string {
	scope := "the last " + strs.Count(r.Days, "day")
	if r.Source != "" {
		scope += ", " + placeName(r.Sources, r.Source) + " alone"
	}
	if r.Sessions == 0 {
		return "No session was used in " + scope + "."
	}
	u := r.Usage
	lines := []string{"**Insights for " + scope + "**", "",
		fmt.Sprintf("**Sessions:** %s | **Messages:** %s | **Tool calls:** %s", strs.Thousands(r.Sessions), strs.Thousands(r.Messages),
			strs.Thousands(r.ToolCalls)),
		fmt.Sprintf("**Tokens:** %s (in %s, out %s, cached %s, reasoning %s)", strs.Thousands(u.Tokens()), strs.Thousands(u.Input),
			strs.Thousands(u.Output), strs.Thousands(u.CacheRead), strs.Thousands(u.Reasoning))}
	if shown := r.Roles.User + r.Roles.Assistant + r.Roles.Tool; r.StoredMessages > shown {
		lines = append(lines, fmt.Sprintf("**Stored messages:** %s (user %s, assistant %s, tool results %s), with those rewound and hidden",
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
		lines = append(lines, "", "**Places:**")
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
		lines = append(lines, "", "**Skills not used in these days:** "+strs.And(names)+".")
	}
	lines = append(lines, "", busiest(r))
	return strings.Join(lines, "\n")
}

// placeName returns the title for the named place, or name when the place is unknown or has no title.
func placeName(places []insights.Tally, name string) string {
	for _, place := range places {
		if place.Name == name {
			return cmp.Or(place.Title, place.Name)
		}
	}
	return name
}

// costParts returns the full call cost: the estimate for the calls with a known price, the amount the providers billed, the calls with
// no price, and the calls that a subscription covered.
func costParts(u insights.Usage) []string {
	var parts []string
	if u.Cost > 0 {
		parts = append(parts, "about "+strs.Money(u.Cost)+" estimated")
	}
	if u.Actual > 0 {
		parts = append(parts, strs.Money(u.Actual)+" billed")
	}
	if u.Unpriced > 0 {
		parts = append(parts, strs.Count(int(u.Unpriced), "call")+" with no price, left out")
	}
	if u.Included > 0 {
		parts = append(parts, strs.Count(int(u.Included), "call")+" covered by a subscription")
	}
	return parts
}

// costWord returns the model call cost in a few words: the dollar amount, "cost unknown" when no call has a price, "included in a
// subscription" when a subscription covered every call, and the count of calls with no price beside a partial dollar amount.
func costWord(u insights.Usage) string {
	switch {
	case u.Calls > 0 && u.Unpriced >= u.Calls:
		return "cost unknown"
	case u.Calls > 0 && u.Included >= u.Calls:
		return "included in a subscription"
	case u.Unpriced > 0:
		return strs.Money(u.Cost) + " and " + strs.Count(int(u.Unpriced), "call") + " with no price"
	}
	return strs.Money(u.Cost)
}

// busiest returns the busiest weekday and hour, the count of active days and the longest streak of active days in a row.
func busiest(r insights.Report) string {
	day := slices.Index(r.Weekdays, slices.Max(r.Weekdays))
	hour := slices.Index(r.Hours, slices.Max(r.Hours))
	said := fmt.Sprintf("**Busiest:** %ss (%s), %s (%s)", time.Weekday(day), strs.Count(int(r.Weekdays[day]), "session"),
		time.Date(2000, 1, 1, hour, 0, 0, 0, time.UTC).Format("3PM"), strs.Count(int(r.Hours[hour]), "session"))
	said += "\n**Active days:** " + strconv.Itoa(r.ActiveDays)
	if r.Streak > 1 {
		said += ", the best streak " + strconv.Itoa(r.Streak) + " days in a row"
	}
	return said
}
