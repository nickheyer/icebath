// Package slash implements the /pause and /unpause commands for local and chat callers.
package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/pause"
	pauseconfig "github.com/nickheyer/icebath/v2/internal/pause/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// lifting lists keywords that disengage an active stop when passed to /pause.
var lifting = []string{"off", "resume", "stop", "disengage"}

type commands struct {
	pause    *pause.Pause
	config   *config.Config
	sessions *sessions.Registry
}

func Register(host *slash.Slash, ps *pause.Pause, cfg *config.Config, stores *sessions.Registry) {
	host.Register(commands{pause: ps, config: cfg, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "pause", Usage: "[all | @profile] [reason] | off | status",
			Help: "Emergency stop: nothing starts automatically and chat messages are dropped until /unpause", Run: c.engage},
		{Name: "unpause", Usage: "[all | @profile]", Help: "Lift the emergency stop /pause put in force", Run: c.lift},
	}
}

// who identifies the caller and verifies chat permissions for /pause and /unpause.
func (c commands) who(ctx context.Context, call *slash.Call, name string) (string, error) {
	store, err := c.sessions.Of(call.Config)
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return "", err
	}
	// Determine the active source from the session's current surface.
	source := sessions.Surface(session)
	if access.Local(source) {
		return strs.Filled(slash.By(ctx), "you in the app"), nil
	}
	switch {
	case !call.Config.GetBool(pauseconfig.Chats):
		return "", errors.New("Emergency stop cannot be used from chat in this profile. Run /" + name + " in the local app.")
	case call.Commands != nil && !slices.Contains(call.Commands, name):
		return "", errors.New("You do not have permission to run /" + name + " in this chat.")
	}
	return strs.Filled(slash.By(ctx), "someone on "+source), nil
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
