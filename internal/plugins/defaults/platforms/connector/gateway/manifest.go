package gateway

import (
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Discord application command limits: commands per application, characters per description, and the option carrying arguments.
const (
	mostCommands = 100
	commandHelp  = 100
	argsOption   = "args"
	// stringOption is Discord's option type for a string.
	stringOption = 3
)

// commandShape is the name Discord accepts for an application command; the connector drops any other entry, never the manifest.
var commandShape = regexp.MustCompile(`^[-_\p{Ll}\p{Lo}\p{N}]{1,32}$`)

// manifest builds the Discord command manifest from the commands the gateway publishes, the same set the native Discord app
// registers: each command with its help as description and, when it takes arguments, one optional string option. Commands still
// arrive as forwarded interactions, so a command needs no handler of its own.
func manifest(commands []gateway.Command) []wire.Command {
	out := []wire.Command{}
	for _, command := range commands {
		name := strings.ToLower(strings.TrimSpace(command.Name))
		if len(out) >= mostCommands || !commandShape.MatchString(name) || slices.ContainsFunc(out, func(known wire.Command) bool { return known.Name == name }) {
			continue
		}
		made := wire.Command{Name: name, Description: strs.Fit(strs.Filled(strs.Line(command.Help), "/"+name), commandHelp, "...")}
		if usage := strs.Line(command.Usage); usage != "" {
			made.Options = []wire.CommandOption{{Type: stringOption, Name: argsOption, Description: strs.Fit(usage, commandHelp, "...")}}
		}
		out = append(out, made)
	}
	return out
}
