package server

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unknownCommand builds an unrecognized slash command message with near matches across profile, quick, project, and client commands.
func (a *Agent) unknownCommand(settings *config.Config, folder, word string, answered []string) string {
	// A command that names a skill which is turned off or not installed says so: "no such command" would hide that it exists.
	if absent := a.absentSkill(settings, folder, word); absent != "" {
		return absent
	}
	var known []string
	for _, command := range a.slash.Commands(settings) {
		if command.Of(folder) {
			known = append(append(known, command.Name), command.Aliases...)
		}
	}
	known = strs.Unique(append(known, answered...))
	if near := diff.Close(strings.ToLower(strings.TrimPrefix(word, "/")), known, 3, 0.6); len(near) > 0 {
		return "There is no command " + word + ". Did you mean /" + strings.Join(near, ", /") + "? Type /help to list the commands."
	}
	return "There is no command " + word + ". Type /help to list the commands, or send it without the slash as a message."
}

// absentSkill returns the answer for a command that names a skill which exists and cannot be invoked from the session's folder: an
// installed skill that is turned off, or an optional skill that is not installed. It is empty when the command names no such skill,
// and for a hosted agent, which loads none of this computer's skills.
func (a *Agent) absentSkill(settings *config.Config, folder, word string) string {
	if a.skills == nil {
		return ""
	}
	if _, hosted := terminal.Hosted(settings); hosted {
		return ""
	}
	absent, ok := a.skills.Scope(settings, folder).Absent(strings.TrimPrefix(word, "/"))
	if !ok {
		return ""
	}
	if absent.Install != "" {
		return "The skill " + absent.Name + " is not installed. Send /skills install " + absent.Install + " to install it, then send " +
			word + " again."
	}
	return "The skill " + absent.Name + " is turned off, so " + word + " does nothing. Turn it on with /skills enable " + absent.Name + "."
}
