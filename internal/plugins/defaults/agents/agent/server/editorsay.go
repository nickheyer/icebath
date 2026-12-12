package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
)

// editorOwn maps the commands an editor has an action of its own for to what the agent answers when one is typed as a message.
var editorOwn = map[string]string{
	"branch": "✗ /branch is your editor's action here: use its fork session action to continue in a copy of this session.",
	"fork":   "✗ /fork is your editor's action here: use its fork session action to continue in a copy of this session.",
}

// EditorActions returns the commands an editor does with an action of its own, which editors are not offered.
func (Editors) EditorActions() []string {
	return slices.Sorted(maps.Keys(editorOwn))
}

// editorAnswer returns what the agent answers when an editor sends text that names a command the editor has an action of its own
// for, and false for any other text. The editor's action wins over a command of the same name, because only it moves the editor
// to the new session.
func editorAnswer(text string) (string, bool) {
	word, _, _ := slash.Split(strings.TrimSpace(text))
	name, slashed := strings.CutPrefix(word, "/")
	answer, own := editorOwn[strings.ToLower(name)]
	if !slashed || !own {
		return "", false
	}
	return answer, true
}

// editorText reports whether word, which names no command, is text for the model because an editor sent it. A person in an editor
// writes lines such as "/explain this" to the model, so the line is a mistyped command only when its first word is close to a real
// one. A caller that asked for the command's answer gets the answer either way.
func (a *Agent) editorText(ctx context.Context, r *run, settings *config.Config, word string, message writing) bool {
	if message.surface != acp.Source || message.outcome != nil {
		return false
	}
	// Project commands are left out when the session's folder cannot be read, as they are from the suggestions.
	folder, _ := a.sessionDir(ctx, r)
	var known []string
	for _, command := range a.slash.Commands(settings) {
		if command.Of(folder) {
			known = append(append(known, command.Name), command.Aliases...)
		}
	}
	known = append(known, message.known...)
	return len(diff.Close(strings.ToLower(strings.TrimPrefix(word, "/")), known, 3, 0.6)) == 0
}

// commanded runs command for call after the checks every command gets: a form of the command that command permissions name on
// its own needs that name from a sender whose commands are limited, a command the chat app did not admit by name (indirect) needs
// its name from such a sender unless every admitted sender can run it, and a command that waits for an idle session is refused
// while a reply runs.
func (a *Agent) commanded(ctx context.Context, r *run, command slash.Command, call *slash.Call, indirect bool) (string, error) {
	if form, ok := command.Form(call.Argument); ok && !call.May(form.Key) {
		return "", fmt.Errorf("Only command admins can run /%s %s here.", command.Name, form.Usage)
	}
	if indirect && !access.Always(command.Name) && !command.Permitted(call.Argument, call.Commands) {
		return "", fmt.Errorf("Only command admins can run /%s here.", command.Name)
	}
	if command.Policy() == slash.BusyIdle {
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			return "", fmt.Errorf("/%s runs when the session is idle. Wait for the reply to finish, or stop it first.", command.Name)
		}
	}
	return command.Run(ctx, call)
}
