package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// blueprintUsage lists the forms /blueprint accepts.
const blueprintUsage = "[<name> [<slot>=<value> ...]]"

// blueprint runs /blueprint: the catalog with no argument; for a matched blueprint without values, a setup the agent leads by asking for
// each value; and with slot=value pairs, a job created at once.
func (c commands) blueprint(ctx context.Context, call *slash.Call) (string, error) {
	cfg, err := c.sessions.Profile(ctx, c.config, call.SessionID)
	if err != nil {
		return "", err
	}
	var tokens []string
	if words, err := strs.Chat(call.Argument); err == nil {
		for _, word := range words {
			tokens = append(tokens, word.Text)
		}
	} else {
		tokens = strings.Fields(call.Argument)
	}
	catalog := c.scheduler.Catalog(cfg)
	if len(tokens) == 0 {
		return catalogText(catalog), nil
	}
	query, values := tokens[0], slotValues(tokens[1:])
	found, candidates := server.MatchBlueprint(catalog, query)
	if found == nil {
		if len(candidates) > 0 {
			lines := []string{fmt.Sprintf("%q matches several blueprints. Which one did you mean?", query), ""}
			for _, b := range candidates {
				lines = append(lines, "- "+b.Key+": "+b.Title)
			}
			return strings.Join(append(lines, "", "Run /blueprint <name> with one of the names above."), "\n"), nil
		}
		return noBlueprint(catalog, query), nil
	}
	b := *found
	if len(values) == 0 {
		if call.SessionID == "" {
			return "", fmt.Errorf("/blueprint %s asks for its values in a session. Open a session, or pass the values as slot=value pairs.", b.Key)
		}
		if err := c.scheduler.Ask(ctx, call.SessionID, server.BlueprintSeed(b), "/blueprint "+b.Key); err != nil {
			return "", err
		}
		return fmt.Sprintf("Setting up %q. %s I will ask you a few things first.", b.Title, strs.Full(server.BlueprintMeaning(cfg, b))), nil
	}
	var origin *runner.Origin
	if call.SessionID != "" {
		origin = &runner.Origin{Session: call.SessionID}
	}
	author, place := chatter(ctx, call)
	job, err := c.scheduler.Instantiate(ctx, cfg, b.Key, values, "", "", origin, author, place)
	if err != nil {
		return "", fmt.Errorf("Could not set up %q: %s Or run /blueprint %s and I will ask you for the values.", b.Title, strs.Full(err.Error()), b.Key)
	}
	return fmt.Sprintf("Scheduled %q (%s), delivering to %s. Manage it with /cron, or ask me to list, pause or remove it.", b.Title,
		job.Schedule.Display, strs.Filled(job.Deliver, runner.Local)), nil
}

// slotValues splits slot=value tokens into values; tokens without a name before "=" are ignored.
func slotValues(tokens []string) map[string]string {
	values := map[string]string{}
	for _, token := range tokens {
		key, value, ok := strings.Cut(token, "=")
		if key = strings.TrimSpace(key); ok && key != "" {
			values[key] = strings.TrimSpace(value)
		}
	}
	return values
}

// catalogText lists every blueprint with how to use /blueprint.
func catalogText(catalog []runner.Blueprint) string {
	if len(catalog) == 0 {
		return "No automation blueprints are available."
	}
	lines := []string{"Automation blueprints. Run /blueprint <name> and I will ask you for what I need:", ""}
	for _, b := range catalog {
		line := "- " + b.Key + ": " + b.Title
		if b.Plugin != "" {
			line += " (from " + b.Plugin + ")"
		}
		lines = append(lines, line, "  "+b.Description)
	}
	return strings.Join(append(lines, "", "To skip the questions, pass values inline, such as /blueprint morning-brief time=08:00."), "\n")
}

// noBlueprint reports that nothing matched query, suggesting keys spelled like it.
func noBlueprint(catalog []runner.Blueprint, query string) string {
	text := fmt.Sprintf("No automation blueprint matches %q.", query)
	if near := server.Closest(catalog, query, 3, 0.4); len(near) > 0 {
		keys := make([]string, len(near))
		for i, b := range near {
			keys[i] = b.Key
		}
		text += " Did you mean " + strs.Or(keys) + "?"
	}
	return text + " Run /blueprint to see them all."
}

// blueprintValues completes blueprint names for the first word and the slots of the chosen blueprint after it.
func (c commands) blueprintValues(ctx context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	catalog := c.scheduler.Catalog(ask.Config)
	if len(ask.Words) == 0 {
		values := make([]slash.Value, 0, len(catalog))
		for _, b := range catalog {
			values = append(values, slash.Value{Text: b.Key, About: b.Title})
		}
		return values
	}
	found, _ := server.MatchBlueprint(catalog, ask.Words[0])
	if found == nil {
		return nil
	}
	given := slotValues(ask.Words[1:])
	var values []slash.Value
	for _, slot := range found.Slots {
		if _, done := given[slot.Name]; !done {
			values = append(values, slash.Value{Text: slot.Name + "=", About: strs.Filled(slot.Help, slot.Label)})
		}
	}
	return values
}
