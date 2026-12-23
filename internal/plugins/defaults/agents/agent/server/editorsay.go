package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
)

// editorOwn lists, in sorted order, the commands that an editor runs as its own action.
var editorOwn = []string{"branch", "fork"}

// EditorActions returns the commands an editor does with an action of its own, which editors are not offered.
func (Editors) EditorActions() []string {
	return slices.Clone(editorOwn)
}

// editorAnswer returns what the agent answers when an editor sends text that names a command the editor has an action of its own
// for, and false for any other text. The editor's action wins over a command of the same name, because only it moves the editor
// to the new session.
func editorAnswer(text string) (string, bool) {
	word, _, _ := slash.Split(strings.TrimSpace(text))
	name, slashed := strings.CutPrefix(word, "/")
	if name = strings.ToLower(name); !slashed || !slices.Contains(editorOwn, name) {
		return "", false
	}
	return "/" + name + " is your editor's action here: use its fork session action to continue in a copy of this session.", true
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

// commandRefusal returns why command is not run for call, by the checks every command gets, or nil when it runs: a form of the
// command that command permissions name on its own needs that name from a sender whose commands are limited, a command the chat app
// did not admit by name (indirect) needs its name from such a sender unless every admitted sender can run it, and a command that
// waits for an idle session is refused while a reply runs.
func (a *Agent) commandRefusal(r *run, command slash.Command, call *slash.Call, indirect bool) error {
	if form, ok := command.Form(call.Argument); ok && !call.May(form.Key) {
		return fmt.Errorf("Only command admins can run /%s %s here.", command.Name, form.Usage)
	}
	if indirect && !access.Always(command.Name) && !command.Permitted(call.Argument, call.Commands) {
		return fmt.Errorf("Only command admins can run /%s here.", command.Name)
	}
	if command.Policy() == slash.BusyIdle {
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			return fmt.Errorf("/%s runs when the session is idle. Wait for the reply to finish, or stop it first.", command.Name)
		}
	}
	return nil
}

// commanded runs command for call after the checks every command gets (commandRefusal), which it makes again as the command starts,
// since a reply may have begun after a caller checked. Once they pass the command is known to run, and a command that changes the
// session claims it there (claiming), after the last check that could refuse it, so the two never disagree. A skill refuses itself as
// it loads when it is turned off where it was sent, so it claims the session as it submits what it loaded (submit) instead. A quick
// command, the only kind of command that is the profile's own (Quicks), claims it as it runs, by the kind it runs as (quick): what it
// runs as was settled when the line was taken, and the settings may say otherwise by now.
func (a *Agent) commanded(ctx context.Context, r *run, command slash.Command, call *slash.Call, indirect bool) (string, error) {
	if err := a.commandRefusal(r, command, call, indirect); err != nil {
		return "", err
	}
	if !command.Skill && !command.Own {
		if err := a.claim(ctx); err != nil {
			return "", err
		}
	}
	return command.Run(ctx, call)
}
