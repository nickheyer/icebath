// /pause and /unpause: the emergency stop of icebath, put in force over everything or over one profile and lifted. At this computer anyone
// may use them; from a chat app those it lets run every command, or these by name, while the settings let chats do so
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

// Words that lift the stop when they are all the command is given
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
			Help: "Emergency stop: nothing starts on its own and no message of a chat is passed on until /unpause", Run: c.engage},
		{Name: "unpause", Usage: "[all | @profile]", Help: "Lift the emergency stop /pause put in force", Run: c.lift},
	}
}

// Who typed the command, as the stop says it: the person a chat app named, else you in the app; or why they may not use it where they
// typed it
func (c commands) who(ctx context.Context, call *slash.Call, name string) (string, error) {
	store, err := c.sessions.Of(call.Config)
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return "", err
	}
	// Where the command was typed is the surface that has the session now, which a message typed there takes up first
	source := sessions.Surface(session)
	if access.Local(source) {
		return strs.Filled(slash.By(ctx), "you in the app"), nil
	}
	switch {
	case !call.Config.GetBool(pauseconfig.Chats):
		return "", errors.New("The emergency stop can't be used from a chat app in this profile. Open icebath on your computer and type /" +
			name + ".")
	case call.Commands != nil && !slices.Contains(call.Commands, name):
		return "", errors.New("You may not use /" + name + " in this chat.")
	}
	return strs.Filled(slash.By(ctx), "someone on "+source), nil
}

// Puts a stop in force, lifts it with off, or says how it stands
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

// Lifts the stop the scope names: every stop that holds the profile of the session with none, the stop of everything with all, the stop
// of a profile with its name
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

// How the emergency stop stands for the profile, with what each feature holds while it is in force
func (c commands) status(cfg *config.Config) string {
	lines := []string{"**Emergency stop**", ""}
	stops := c.pause.Stops()
	if len(stops) == 0 {
		lines = append(lines, "Nothing is paused. /pause stops everything icebath does by itself, /pause @profile one profile.")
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
