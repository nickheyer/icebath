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

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// quickTimeout bounds execution time for quick shell commands.
const quickTimeout = 30 * time.Second

// quickEntry extracts the type and command for quick command name, or returns false.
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

// quick executes a profile quick command (either alias expansion or shell execution). kind and command are what the quick command was
// when the sender's line was taken (Quicks), and it claims the session by that kind, the one it runs as, whatever the settings say by
// now: a quick command that stands for another claims nothing, since that command runs in its place as the sender would have typed
// it and makes a claim of its own, and one of any other kind claims the session here, before anything it does (commanded).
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
		// The target runs as the sender of the quick command: under their command permissions, under their name and standing, and
		// for their chat app, as the quick command itself was judged, so it reaches nothing the sender could not have typed. It answers
		// the sender as it would have if they had typed it: a caller that asked for the answer takes the target's answer and the view
		// it opens, in the folder the quick command was sent from. It claims the session for the surface the quick command came from
		// as that command would have, which claimed nothing itself: only when it runs and changes the session.
		by, _ := ctx.Value(sentByKey{}).(sentBy)
		return "", a.wrote(ctx, call.SessionID, writing{text: target, derived: true, commands: call.Commands, answered: call.Answered,
			picks: by.picks, platform: by.platform, asker: by.asker, stand: by.stand, byline: byline{author: by.author}, app: call.Platform,
			outcome: by.answer.outcome, uiAction: by.answer.uiAction, notify: by.answer.notify, folder: by.answer.folder,
			known: by.answer.known, claims: by.surface})
	case agentconfig.QuickExec:
		if err := a.claim(ctx); err != nil {
			return "", err
		}
		line := strings.TrimSpace(word + " " + call.Argument)
		started := a.aside(func() {
			said, failed := a.runQuick(r, command)
			a.postAnswer(r, line, said, failed)
		})
		if !started {
			return "", errors.New("icebath is closing, so the quick command did not run.")
		}
		return "", nil
	}
	return "", oddKind(word, shown)
}

// oddKind returns an error for an unrecognized quick command type.
func oddKind(word string, shown map[string]any) error {
	return fmt.Errorf("The quick command %s has the kind “%s”, which is neither exec nor alias. Change it in /settings.", word,
		strings.TrimSpace(cast.ToString(shown["type"])))
}

// quickTarget resolves an alias chain to its target slash command, rejecting cycles.
func (a *Agent) quickTarget(settings *config.Config, word, command string) (string, error) {
	raw, _ := settings.Get(agentconfig.QuickCommands).(map[string]any)
	passed := []string{word}
	for {
		target := "/" + strings.TrimPrefix(strings.TrimSpace(command), "/")
		next, words, _ := strings.Cut(target, " ")
		if slices.ContainsFunc(passed, func(name string) bool { return strings.EqualFold(name, next) }) {
			if len(passed) == 1 {
				return "", fmt.Errorf("The quick command %s refers to itself. Change it in /settings.", word)
			}
			return "", fmt.Errorf("The quick commands %s form a cycle. Change them in /settings.", strs.And(passed))
		}
		// Follow alias chains only through user-defined quick commands.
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

// runQuick executes a quick shell command in the session environment and redacts secrets. It returns what the command said, and
// whether it failed to run or ended with nothing but a failing exit code.
func (a *Agent) runQuick(r *run, command string) (string, bool) {
	// A process that started before the profile was marked still answers its slash commands, so the marker is read here.
	if refused := profile.RunsElsewhere(a.config.In(r.profileName())); refused != "" {
		return refused, true
	}
	ran, err := a.sessionCommand(a.ctx, r, command, quickTimeout)
	switch {
	case err != nil:
		return "The quick command could not run: " + terminal.RedactError(strings.TrimSuffix(err.Error(), ".")), true
	case ran.TimedOut:
		return "The quick command did not finish within " + strs.Span(quickTimeout) + " and was stopped.", true
	}
	output := strings.TrimSpace(ran.Output)
	if output == "" {
		if ran.Code != 0 {
			return fmt.Sprintf("The quick command exited with code %d and printed nothing.", ran.Code), true
		}
		return "The quick command printed nothing.", false
	}
	note := "```\n" + output + "\n```"
	if ran.Code != 0 {
		note += fmt.Sprintf("\n\nIt exited with code %d.", ran.Code)
	}
	return note, false
}

// Quicks returns the profile's custom quick commands as slash.Command entries.
func (a *Agent) Quicks(cfg *config.Config) []slash.Command {
	raw, _ := cfg.Get(agentconfig.QuickCommands).(map[string]any)
	// Read help text from raw unexpanded settings so variable placeholders stay literal.
	written, _ := cfg.Written(agentconfig.QuickCommands).(map[string]any)
	var out []slash.Command
	shape := named()
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if !shape.MatchString("/" + name) {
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

// quickHelp returns the help text for a quick command from its unexpanded entry.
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
