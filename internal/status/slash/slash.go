package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/surface"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Usage string for the /system slash command.
const usage = "[all|deep] [section] | dump [keys]"

// here reports whether call comes from one of icebath's own clients or the command line, where partial secret characters are shown on
// the person's own screen instead of in a chat.
func here(call *slash.Call) bool {
	return surface.IsOwn(call.Platform)
}

type commands struct {
	status *status.Status
}

func Register(registry *slash.Slash, su *status.Status) {
	registry.Register(commands{status: su})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "system", UiAction: slash.OpenView("system"), Usage: usage, Help: "Show installation status for icebath, models, chat apps, and the server", Run: c.system},
	}
}

// system handles the /system slash command for brief, full, deep, or section-filtered reports.
func (c commands) system(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if slash.Asked(words, 0) || len(words) == 1 && slash.Helping(words[0].Text) {
		return "Usage: /system " + usage + "\n\nSections: " + sections() + ".", nil
	}
	given, err := slash.Parse("system", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	if len(given.Words) > 0 && strings.EqualFold(given.Words[0], "dump") {
		return c.dump(ctx, call, given)
	}
	// Remaining words form the requested section name or title
	depth := status.Brief
	var named []string
	for _, word := range given.Words {
		switch lower := strings.ToLower(word); lower {
		case "all", "full":
			depth = max(depth, status.Full)
		case "deep":
			depth = status.Deep
		default:
			named = append(named, lower)
		}
	}
	section := strings.Join(named, " ")
	if section != "" {
		depth = max(depth, status.Full)
	}
	form := status.Set
	if here(call) {
		form = status.Ends
	}
	report := c.status.Report(ctx, call.Config, depth, form, section)
	if section != "" && len(report.Sections) == 0 {
		if found, ok := titled(ctx, c.status, call.Config, section); ok {
			report = c.status.Report(ctx, call.Config, depth, form, found)
		}
	}
	if section != "" && len(report.Sections) == 0 {
		return slash.Answered("", given.Wrong("Unknown section "+section+". Available sections: "+sections()+"."))
	}
	text := report.Markdown()
	if depth == status.Brief {
		text += "\nRun /system all for all sections, /system deep to include live service checks, or /system <section>."
	}
	return text, nil
}

// dump handles /system dump, masking secrets unless keys is specified in an icebath client or on the command line.
func (c commands) dump(ctx context.Context, call *slash.Call, given slash.Given) (string, error) {
	keys := false
	for _, word := range given.Words[1:] {
		if !strings.EqualFold(word, "keys") {
			return slash.Answered("", given.Wrong("Invalid argument; /system dump only accepts keys."))
		}
		keys = true
	}
	if keys && !here(call) {
		return slash.Answered("", given.Wrong("Partial keys are only shown in an icebath client or on the command line. Run /system dump to show each key as set."))
	}
	said := "Paste this when asking for help. Keys and passwords only show as set, and other detected secrets are masked."
	if keys {
		said = "Keys show their first and last four characters, so share this only with someone you trust."
	}
	return "```\n" + c.status.Dump(ctx, call.Config, keys) + "```\n\n" + said, nil
}

// sections returns a comma-separated list of standard section names.
func sections() string {
	var names []string
	for _, section := range status.Named() {
		names = append(names, section.Name)
	}
	return strings.Join(names, ", ")
}

// titled resolves a section display title or name to its canonical section name.
func titled(ctx context.Context, su *status.Status, cfg *config.Config, typed string) (string, bool) {
	for _, section := range status.Named() {
		if strings.EqualFold(section.Title, typed) {
			return section.Name, true
		}
	}
	for _, section := range su.Report(ctx, cfg, status.Full, status.Set, "").Sections {
		if strings.EqualFold(section.Title, typed) || strings.EqualFold(section.Name, typed) {
			return section.Name, true
		}
	}
	return "", false
}
