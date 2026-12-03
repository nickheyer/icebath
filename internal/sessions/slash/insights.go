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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// What /insights takes
const insightsUsage = "[days] [place] [--days N] [--source place]"

// Days /insights reads when it is given none
const insightsDays = 30

// A dash a phone puts in place of the two of an option of /insights, such as —days
var dashed = regexp.MustCompile(`[\x{2012}\x{2013}\x{2014}\x{2015}](days|source)\b`)

// What /insights says when asked what it takes
const insightsGuide = "/insights shows what your sessions came to lately: sessions, messages, tokens and their cost by model, the places they " +
	"came from, the tools and skills the agent used, and when you were busiest.\n" +
	"/insights 7 reads the last 7 days (30 when no number is given), /insights telegram the sessions of one place alone, and both go together " +
	"as /insights 7 telegram. --days and --source say the same."

// /insights in a chat app: what the sessions of the profile came to over the last days, those of one place alone when a word names it,
// as a short report a session reads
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
			return "", given.Wrong("Name one place, such as telegram.")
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

// The report as a session reads it: what the sessions came to, their cost said whole, then the models, places, tools and skills used most,
// the busiest day and hour and the best streak
func reported(r insights.Report) string {
	scope := "the last " + strs.Count(r.Days, "day")
	if r.Source != "" {
		scope += ", " + placeName(r.Sources, r.Source) + " alone"
	}
	if r.Sessions == 0 {
		return "No session was used in " + scope + "."
	}
	u := r.Usage
	lines := []string{"**Insights of " + scope + "**", "",
		fmt.Sprintf("**Sessions:** %s | **Messages:** %s | **Tool calls:** %s", strs.Thousands(r.Sessions), strs.Thousands(r.Messages),
			strs.Thousands(r.ToolCalls)),
		fmt.Sprintf("**Tokens:** %s (in %s, out %s, cached %s, reasoning %s)", strs.Thousands(u.Tokens()), strs.Thousands(u.Input),
			strs.Thousands(u.Output), strs.Thousands(u.CacheRead), strs.Thousands(u.Reasoning))}
	if r.Finished > 0 {
		lines = append(lines, "**Active time:** about "+render.Elapsed(r.Active)+" | **Average session:** about "+
			render.Elapsed(r.Active/time.Duration(r.Finished)))
	}
	if cost := costParts(u); len(cost) > 0 {
		lines = append(lines, "**Cost:** "+strings.Join(cost, " | "))
	}
	if len(r.Models) > 0 {
		lines = append(lines, "", "**Models:**")
		for _, m := range r.Models[:min(5, len(r.Models))] {
			on := ""
			if m.Provider != "" {
				on = " on " + m.Provider
			}
			lines = append(lines, fmt.Sprintf("  %s%s: %s, %s tokens, %s", strs.Clip(m.Model, 40), on, strs.Count(int(m.Sessions), "session"),
				strs.Thousands(m.Tokens()), costWord(m.Usage)))
		}
	}
	if len(r.Sources) > 1 && r.Source == "" {
		lines = append(lines, "", "**Places:**")
		for _, place := range r.Sources {
			lines = append(lines, fmt.Sprintf("  %s: %s, %s", cmp.Or(place.Title, place.Name), strs.Count(int(place.Count), "session"),
				strs.Count(int(place.Messages), "message")))
		}
	}
	if len(r.Tools) > 0 {
		lines = append(lines, "", "**Top tools:**")
		for _, tool := range r.Tools[:min(8, len(r.Tools))] {
			lines = append(lines, fmt.Sprintf("  %s: %s (%.1f%%)", tool.Name, strs.Count(int(tool.Count), "call"), tool.Share))
		}
	}
	if used := r.Skills.Used; len(used) > 0 {
		lines = append(lines, "", "**Top skills:**")
		for _, skill := range used[:min(5, len(used))] {
			lines = append(lines, fmt.Sprintf("  %s: %s, %s, last used %s", skill.Name, strs.Count(int(skill.Loads), "load"),
				strs.Count(int(skill.Edits), "change"), skill.Last.Local().Format("Jan 2")))
		}
	}
	if unused := r.Skills.Unused; r.Skills.Read && len(unused) > 0 {
		var names []string
		for _, skill := range unused[:min(5, len(unused))] {
			names = append(names, skill.Name)
		}
		if rest := len(unused) - len(names); rest > 0 {
			names = append(names, strconv.Itoa(rest)+" more")
		}
		lines = append(lines, "", "**Skills not used in these days:** "+strs.And(names)+".")
	}
	lines = append(lines, "", busiest(r))
	return strings.Join(lines, "\n")
}

// What the place is called, its name where nothing calls it otherwise
func placeName(places []insights.Tally, name string) string {
	for _, place := range places {
		if place.Name == name {
			return cmp.Or(place.Title, place.Name)
		}
	}
	return name
}

// What the calls cost, said whole: the estimate of what could be priced, what the providers billed, the calls left out for want of a price
// and those a subscription covers
func costParts(u insights.Usage) []string {
	var parts []string
	if u.Cost > 0 {
		parts = append(parts, "about "+render.Money(u.Cost)+" estimated")
	}
	if u.Actual > 0 {
		parts = append(parts, render.Money(u.Actual)+" billed")
	}
	if u.Unpriced > 0 {
		parts = append(parts, strs.Count(int(u.Unpriced), "call")+" with no price, left out")
	}
	if u.Included > 0 {
		parts = append(parts, strs.Count(int(u.Included), "call")+" covered by a subscription")
	}
	return parts
}

// Cost of a model's calls in a word: its dollars, unknown when none of them could be priced, included when a subscription covers them
// all, and the calls left out beside dollars that hold only some of them
func costWord(u insights.Usage) string {
	switch {
	case u.Calls > 0 && u.Unpriced >= u.Calls:
		return "cost unknown"
	case u.Calls > 0 && u.Included >= u.Calls:
		return "included in a subscription"
	case u.Unpriced > 0:
		return render.Money(u.Cost) + " and " + strs.Count(int(u.Unpriced), "call") + " with no price"
	}
	return render.Money(u.Cost)
}

// The busiest day of the week and hour of the day, the days a session started on and the most of them in a row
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
