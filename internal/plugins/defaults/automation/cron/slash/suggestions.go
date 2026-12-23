package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// suggestionsUsage is the syntax of /suggestions.
const suggestionsUsage = "[accept <number|id>|dismiss <number|id>|catalog|clear]"

// suggestions lists pending suggested automations, schedules or dismisses one, adds the catalog starters, or clears accepted records.
func (c commands) suggestions(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	verb, rest, _ := strings.Cut(strings.TrimSpace(call.Argument), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(verb) {
	case "", "list":
		listed, err := c.scheduler.Pending(cfg)
		if err != nil {
			return "", err
		}
		if len(listed) == 0 {
			return "No suggested automations right now. Run /suggestions catalog to add the starter set, or /blueprint to browse " +
				"blueprints.", nil
		}
		lines := []string{"Suggested automations. Schedule one with /suggestions accept <number>, or dismiss it with /suggestions " +
			"dismiss <number>:", ""}
		for i, g := range listed {
			lines = append(lines, fmt.Sprintf("%d. %s [%s] (%s)", i+1, g.Title, g.Schedule, g.Source))
			if d := strings.TrimSpace(g.Description); d != "" {
				lines = append(lines, "   "+d)
			}
		}
		return strings.Join(lines, "\n"), nil
	case "accept", "add", "schedule":
		if rest == "" {
			return "", fmt.Errorf("Usage: /suggestions accept <number|id>. Run /suggestions to list them.")
		}
		g, err := c.scheduler.Suggested(cfg, rest)
		if err != nil {
			return "", err
		}
		// The job delivers back to the chat that accepted it.
		var origin *runner.Origin
		if call.SessionID != "" {
			origin = &runner.Origin{Session: call.SessionID}
		}
		author, place := chatter(ctx, call)
		job, err := c.scheduler.Accept(ctx, cfg, g.ID, origin, author, place)
		if err != nil {
			return "", err
		}
		lines := []string{"Scheduled " + job.Title() + " (" + job.Schedule.Display + "). Manage it with /cron."}
		return strings.Join(append(lines, c.scheduler.Notices(cfg, job, "", true)...), "\n"), nil
	case "dismiss", "no", "reject":
		if rest == "" {
			return "", fmt.Errorf("Usage: /suggestions dismiss <number|id>. Run /suggestions to list them.")
		}
		g, err := c.scheduler.Suggested(cfg, rest)
		if err != nil {
			return "", err
		}
		if _, err := c.scheduler.Dismiss(ctx, cfg, g.ID); err != nil {
			return "", err
		}
		return "Dismissed " + g.Title + ". It will not be suggested again.", nil
	case "catalog":
		added, err := c.scheduler.Starters(ctx, cfg)
		if err != nil {
			return "", err
		}
		if len(added) == 0 {
			return "No new catalog automations to add: each was already offered, accepted or dismissed, or the suggestion list is " +
				"full. Run /suggestions to see the pending ones.", nil
		}
		titles := make([]string, len(added))
		for i, g := range added {
			titles[i] = g.Title
		}
		return "Added " + strs.Count(len(added), "suggestion") + ": " + strs.And(titles) + ". Run /suggestions to review them.", nil
	case "clear":
		cleared, err := c.scheduler.ClearSuggestions(ctx, cfg)
		if err != nil {
			return "", err
		}
		return "Cleared " + strs.Count(cleared, "accepted suggestion record") + ". Dismissed ones are kept so they are not suggested " +
			"again.", nil
	}
	return "Usage: /suggestions " + suggestionsUsage, nil
}
