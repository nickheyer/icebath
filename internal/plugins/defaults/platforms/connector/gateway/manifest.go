package gateway

import (
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Discord application command limits: commands per application, characters per description, and the option carrying arguments.
const (
	mostCommands = 100
	commandHelp  = 100
	argsOption   = "args"
	// stringOption is Discord's option type for a string.
	stringOption = 3
)

// commandShaped reports whether name is one Discord accepts for an application command: 1 to 32 characters, each a lowercase letter
// (Ll), a letter without case (Lo), a number (N), '-' or '_'. The connector drops any other entry, never the manifest. It is the
// regular expression ^[-_\p{Ll}\p{Lo}\p{N}]{1,32}$ written as a loop, because compiling that expression copies the large letter
// and number class once for each of its 32 repetitions.
func commandShaped(name string) bool {
	n := 0
	for _, r := range name {
		if r != '-' && r != '_' && !unicode.In(r, unicode.Ll, unicode.Lo, unicode.N) {
			return false
		}
		n++
	}
	return n >= 1 && n <= 32
}

// manifest builds the Discord command manifest from the commands the gateway publishes, the same set the native Discord app
// registers: each command with its help as description and, when it takes arguments, one optional string option. Commands still
// arrive as forwarded interactions, so a command needs no handler of its own.
func manifest(commands []gateway.Command) []wire.Command {
	out := []wire.Command{}
	for _, command := range commands {
		name := strings.ToLower(strings.TrimSpace(command.Name))
		if len(out) >= mostCommands || !commandShaped(name) || slices.ContainsFunc(out, func(known wire.Command) bool { return known.Name == name }) {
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
