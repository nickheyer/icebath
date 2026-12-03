package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words /system takes
const usage = "[all|deep] [section] | dump [keys]"

// Session source of the terminal app, where a report shows each secret by its ends
const app = "tui"

type commands struct {
	status *status.Status
}

func Register(registry *slash.Slash, su *status.Status) {
	registry.Register(commands{status: su})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "system", Usage: usage, Help: "Show how this install stands: icebath, models, chat apps, the server and the rest", Run: c.system},
	}
}

// The report of the install as the profile of the session has it: a line or two of each feature with no words, every section with all,
// the checks that reach out with deep, and one section when named. Read anywhere but the terminal app, each secret shows only as set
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
	// The words that name no depth name the section, a title of several words among them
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
	if call.Platform == app {
		form = status.Ends
	}
	report := c.status.Report(ctx, call.Config, depth, form, section)
	if section != "" && len(report.Sections) == 0 {
		if found, ok := titled(ctx, c.status, call.Config, section); ok {
			report = c.status.Report(ctx, call.Config, depth, form, found)
		}
	}
	if section != "" && len(report.Sections) == 0 {
		return slash.Answered("", given.Wrong("No section is named "+section+". Sections: "+sections()+"."))
	}
	text := report.Markdown()
	if depth == status.Brief {
		text += "\nType /system all for every section, /system deep to ask services how they answer too, or /system and a section's name."
	}
	return text, nil
}

// The setup summary to paste when asking for help, in a block a session shows as it is: each key only as set, its ends with keys, which only
// the terminal app shows, as a chat may be read by others and keeps what it is sent
func (c commands) dump(ctx context.Context, call *slash.Call, given slash.Given) (string, error) {
	keys := false
	for _, word := range given.Words[1:] {
		if !strings.EqualFold(word, "keys") {
			return slash.Answered("", given.Wrong("/system dump takes keys alone after it."))
		}
		keys = true
	}
	if keys && call.Platform != app {
		return slash.Answered("", given.Wrong("The ends of keys are shown in the terminal app alone. Send /system dump for the summary with "+
			"each key shown as set."))
	}
	said := "Paste this when you ask for help. Keys and passwords show only as set, and what else reads as a secret is masked."
	if keys {
		said = "Keys show by their first and last four characters, so share this only with someone you trust."
	}
	return "```\n" + c.status.Dump(ctx, call.Config, keys) + "```\n\n" + said, nil
}

// Names of the sections every install has, as a person types them
func sections() string {
	var names []string
	for _, section := range status.Named() {
		names = append(names, section.Name)
	}
	return strings.Join(names, ", ")
}

// Name of the section a person typed the title of, in any case, such as chat apps for chats; among the sections of the report too, for
// those of a name of their own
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
