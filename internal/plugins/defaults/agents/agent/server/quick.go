package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a quick command's shell command may run before it is stopped
const quickTimeout = 30 * time.Second

// Longest output of a quick command shown, the end kept
const quickOutput = 4000

// The quick command of the setting's value under the name: its kind and command. false when it has none by that name or no command
func quickEntry(raw map[string]any, name string) (kind, command string, ok bool) {
	entry, _ := raw[name].(map[string]any)
	command = strings.TrimSpace(fmt.Sprint(entry["command"]))
	if entry["command"] == nil || command == "" {
		return "", "", false
	}
	kind = strings.ToLower(strings.TrimSpace(fmt.Sprint(entry["type"])))
	if entry["type"] == nil || kind == "" {
		kind = agentconfig.QuickExec
	}
	return kind, command, true
}

// Runs a quick command of the session's profile: a shortcut sent on as the command it stands for with what was typed after it, a shell
// command run where the session's commands run with its output told once it ends. Shown is its entry as it is written, what a refusal says
// of it
func (a *Agent) quick(ctx context.Context, call *slash.Call, name, kind, command string, shown map[string]any) (string, error) {
	r, err := a.run(call.SessionID)
	if err != nil {
		return "", err
	}
	word := "/" + name
	switch kind {
	case agentconfig.QuickAlias:
		target, err := a.quickTarget(call.Config, word, command)
		if err != nil {
			return "", err
		}
		if call.Argument != "" {
			target += " " + call.Argument
		}
		return "", a.Message(ctx, call.SessionID, target, false, false)
	case agentconfig.QuickExec:
		line := strings.TrimSpace(word + " " + call.Argument)
		started := a.aside(func() {
			a.tell(r, echo(line)+"\n\n"+a.runQuick(r, command))
		})
		if !started {
			return "", errors.New("icebath is closing, so the quick command did not run.")
		}
		return "", nil
	}
	return "", oddKind(word, shown)
}

// Refusal of a quick command whose kind is neither exec nor alias, the kind said as its entry is written
func oddKind(word string, shown map[string]any) error {
	return fmt.Errorf("The quick command %s has the kind “%s”, which is neither exec nor alias. Change it in /settings.", word,
		strings.TrimSpace(cast.ToString(shown["type"])))
}

// The command a shortcut stands for at the end of its chain: a shortcut to a shortcut followed on to the first command the slash list
// runs that is no shortcut of the user's, the words each one gave kept in front of what was typed. An error naming the shortcuts when the
// chain comes back to one it passed, however long it is
func (a *Agent) quickTarget(settings *config.Config, word, command string) (string, error) {
	raw, _ := settings.Get(agentconfig.QuickCommands).(map[string]any)
	passed := []string{word}
	for {
		target := "/" + strings.TrimPrefix(strings.TrimSpace(command), "/")
		next, words, _ := strings.Cut(target, " ")
		if slices.ContainsFunc(passed, func(name string) bool { return strings.EqualFold(name, next) }) {
			if len(passed) == 1 {
				return "", fmt.Errorf("The quick command %s stands for itself. Change it in /settings.", word)
			}
			return "", fmt.Errorf("The quick commands %s stand for each other. Change them in /settings.", strs.And(passed))
		}
		// The chain goes on only through a shortcut the slash list would run under the name, never past a command it ranks first
		found, _, ok := a.slash.Command(settings, next)
		if !ok || !found.Own {
			return target, nil
		}
		kind, deeper, ok := quickEntry(raw, found.Name)
		if !ok || kind != agentconfig.QuickAlias {
			return target, nil
		}
		passed = append(passed, next)
		command = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(deeper), "/") + " " + words)
	}
}

// What a quick command's shell command printed, run where the session's commands run, its secrets taken out
func (a *Agent) runQuick(r *run, command string) string {
	ran, err := a.sessionCommand(a.ctx, r, command, quickTimeout)
	switch {
	case err != nil:
		return "✗ The quick command could not run: " + terminal.RedactError(strings.TrimSuffix(err.Error(), "."))
	case ran.TimedOut:
		return "✗ The quick command did not finish within " + strs.Span(quickTimeout) + " and was stopped."
	}
	output := strings.TrimSpace(ran.Output)
	if output == "" {
		if ran.Code != 0 {
			return fmt.Sprintf("✗ The quick command exited with code %d and printed nothing.", ran.Code)
		}
		return "The quick command printed nothing."
	}
	if tail := strs.Tail(output, quickOutput); tail != output {
		output = "..." + tail
	}
	note := "```\n" + output + "\n```"
	if ran.Code != 0 {
		note += fmt.Sprintf("\n\nIt exited with code %d.", ran.Code)
	}
	return note
}

// Quick commands of the profile of the settings as commands of the user's own, so a session lists and runs those of its own profile and
// none of them shadows another command
func (a *Agent) Quicks(cfg *config.Config) []slash.Command {
	raw, _ := cfg.Get(agentconfig.QuickCommands).(map[string]any)
	// What the slash list says of each is read as it is written, so no help shows the value of a variable its command names
	written, _ := cfg.Written(agentconfig.QuickCommands).(map[string]any)
	var out []slash.Command
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if !named.MatchString("/" + name) {
			continue
		}
		kind, command, ok := quickEntry(raw, name)
		if !ok {
			continue
		}
		shown, _ := written[name].(map[string]any)
		out = append(out, slash.Command{Name: name, Help: quickHelp(shown, kind), Own: true,
			Run: func(ctx context.Context, call *slash.Call) (string, error) {
				return a.quick(ctx, call, name, kind, command, shown)
			}})
	}
	return out
}

// Words the slash list shows for a quick command of the kind, read from its entry as it is written: its description, otherwise what it runs
// or the command it stands for
func quickHelp(shown map[string]any, kind string) string {
	if help := strings.TrimSpace(cast.ToString(shown["description"])); help != "" {
		return help
	}
	command := strings.TrimSpace(cast.ToString(shown["command"]))
	if kind == agentconfig.QuickAlias {
		return "Same as /" + strings.TrimPrefix(command, "/")
	}
	return "Run " + command
}
