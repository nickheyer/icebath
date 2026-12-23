package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	commands *slash.Registry
}

// Register adds the check that names every slash command, and every name of one, the registry leaves out, so no command is hidden
// without a word.
func Register(host *doctor.Doctor, commands *slash.Slash) {
	host.Register(checks{commands: &commands.Registry})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "slash.names", Title: "Slash command names", Area: doctor.AreaExtensions, Order: 5, Run: c.names}}
}

// names reports each drop of the profile's commands: a fault of icebath's own as a failure, and a skill, an extension command, a
// project command or a command of the profile's own that is hidden as a warning that says what to rename.
func (c checks) names(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, drop := range c.commands.Dropped(cfg) {
		out = append(out, finding(drop))
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every slash command has a name of its own"})
	}
	return out, nil
}

// finding says what drop hides, what holds it, and what to do about it.
func finding(drop slash.Drop) doctor.Finding {
	found := doctor.Finding{Status: doctor.Warn, Key: drop.Owner + ":" + drop.Command + ":" + drop.Name, Detail: drop.String()}
	lost := drop.Source.Said(drop.Command)
	switch {
	case drop.Command == "":
		found.Text = "A slash command with no name is hidden"
	case drop.Holder == "":
		found.Text = strs.Capital(lost) + " does nothing on the server and is hidden"
	case drop.Defect() && drop.HolderSource == slash.SourceIcebath:
		found.Text = "Two features of icebath claim /" + drop.Name
	case drop.Name != drop.Command:
		found.Text = "The alias /" + drop.Name + " of " + lost + " is hidden by " + drop.HolderSource.Said(drop.Holder)
	default:
		found.Text = strs.Capital(lost) + " is hidden by " + drop.HolderSource.Said(drop.Holder)
	}
	switch drop.Source {
	case slash.SourceIcebath:
		found.Status = doctor.Fail
		found.Fix = "This is a fault in icebath itself, not in your settings. Update icebath with /update."
	case slash.SourceSkill:
		found.Fix = "Rename the skill so its command has a name of its own."
	case slash.SourceExtension:
		found.Fix = "Rename the command in the extension that adds it."
	case slash.SourceOwn:
		found.Fix = "Give your command a name of its own."
	case slash.SourceProject:
		found.Fix = "Rename the command in the project's extension."
	}
	return found
}
