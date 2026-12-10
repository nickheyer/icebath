package server

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// unknownCommand builds an unrecognized slash command message with near matches across profile, quick, project, and client commands.
func (a *Agent) unknownCommand(settings *config.Config, folder, word string, answered []string) string {
	var known []string
	for _, command := range a.slash.Commands(settings) {
		if command.Of(folder) {
			known = append(append(known, command.Name), command.Aliases...)
		}
	}
	known = strs.Unique(append(known, answered...))
	if near := diff.Close(strings.ToLower(strings.TrimPrefix(word, "/")), known, 3, 0.6); len(near) > 0 {
		return "✗ There is no command " + word + ". Did you mean /" + strings.Join(near, ", /") + "? Type /help to list the commands."
	}
	return "✗ There is no command " + word + ". Type /help to list the commands, or send it without the slash as a message."
}
