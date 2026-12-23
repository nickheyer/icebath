// Package slash implements the /pause and /unpause commands for local and chat callers.
package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/pause"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lifting lists keywords that disengage an active stop when passed to /pause.
var lifting = []string{"off", "resume", "stop", "disengage"}

type commands struct {
	pause  *pause.Pause
	config *config.Config
}

func Register(host *slash.Slash, ps *pause.Pause, cfg *config.Config) {
	host.Register(commands{pause: ps, config: cfg})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "pause", Usage: "[all | @profile] [reason] | off | status",
			Help: "Emergency stop: nothing starts automatically and chat messages are dropped until /unpause", Run: c.engage},
		{Name: "unpause", Usage: "[all | @profile]", Help: "Lift the emergency stop /pause put in force", Run: c.lift},
	}
}

// who identifies the caller and verifies chat permissions for /pause and /unpause. The caller is judged by who sent the command and the
// platform it was called with, never by which surface used the session last: a command with a sender (tools.AuthorOf) is held to the
// chat rules even while a window holds its session, as one a chat sender set to run later is.
func (c commands) who(ctx context.Context, call *slash.Call, name string) (string, error) {
	source := strings.ToLower(strings.TrimSpace(call.Platform))
	by := tools.AuthorOf(ctx)
	if by == (tools.Author{}) && access.Local(source) {
		return strs.Filled(slash.By(ctx), "you in your icebath client"), nil
	}
	switch {
	case !call.Config.GetBool(pauseconfig.Chats):
		return "", errors.New("Emergency stop cannot be used from chat in this profile. Run /" + name + " from your icebath client.")
	case call.Commands != nil && !slices.Contains(call.Commands, name):
		return "", errors.New("You do not have permission to run /" + name + " in this chat.")
	}
	return strs.Filled(slash.By(ctx), by.Name, "someone on "+source), nil
}

// engage activates a stop, lifts it on a lifting keyword, or prints status.
func (c commands) engage(ctx context.Context, call *slash.Call) (string, error) {
	argument := strings.TrimSpace(call.Argument)
	switch lowered := strings.ToLower(argument); {
	case slices.Contains(lifting, lowered):
		return c.lift(ctx, &slash.Call{SessionID: call.SessionID, Config: call.Config, Commands: call.Commands, Platform: call.Platform})
	case lowered == "status", slash.Helping(lowered):
		return c.status(call.Config), nil
	}
	by, err := c.who(ctx, call, "pause")
	if err != nil {
		return "", err
	}
	word, reason, _ := strings.Cut(argument, " ")
	profile := ""
	switch {
	case strings.EqualFold(word, pause.Everything):
	case strings.HasPrefix(word, "@"):
		if profile, err = c.pause.Scope(word); err != nil {
			return "", err
		}
	default:
		reason = argument
	}
	stop, already, stopped, err := c.pause.Engage(ctx, profile, by, reason)
	if err != nil {
		return "", err
	}
	return pause.Engaged(stop, already && strings.TrimSpace(reason) == "", stopped > 0), nil
}

// lift removes active stops for the specified scope, or both global and profile stops by default.
func (c commands) lift(ctx context.Context, call *slash.Call) (string, error) {
	if _, err := c.who(ctx, call, "unpause"); err != nil {
		return "", err
	}
	// The emergency stop is a protection, so a sender who may not lower one does not lift it.
	if why := tools.GuardOf(ctx); why != "" {
		return "", errors.New("/unpause lifts the emergency stop, so it was not run. " + why)
	}
	word := strings.TrimSpace(call.Argument)
	scopes := []string{"", call.Config.Profile()}
	if word != "" {
		profile, err := c.pause.Scope(word)
		if err != nil {
			return "", err
		}
		scopes = []string{profile}
	}
	lifted, err := c.pause.Lift(ctx, scopes...)
	if err != nil {
		return "", err
	}
	still, held := c.pause.Paused(call.Config.Profile())
	return pause.Lifted(lifted, still, held), nil
}

// status formats active stops and held work categories for the current profile.
func (c commands) status(cfg *config.Config) string {
	lines := []string{"**Emergency stop**", ""}
	stops := c.pause.Stops()
	if len(stops) == 0 {
		lines = append(lines, "Nothing is paused. Run /pause to stop automatic work, or /pause @profile for one profile.")
	}
	for _, stop := range stops {
		line := "- " + strs.Capital(stop.Scope()) + " is paused"
		if since := stop.Since(); since != "" {
			line += " " + since
		}
		lines = append(lines, line+".")
	}
	if holds := c.pause.Holds(cfg); len(holds) > 0 {
		lines = append(lines, "", "While it is paused:")
		for _, hold := range holds {
			line := "- " + hold.Title + ": " + hold.Resume
			if hold.Waiting > 0 {
				line += " Waiting now: " + strs.Number(float64(hold.Waiting)) + "."
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
