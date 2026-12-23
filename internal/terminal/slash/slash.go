package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	terminal *terminal.Terminal
}

// Register adds /sandbox (alias /backends) to registry.
func Register(registry *slash.Registry, host *terminal.Terminal) {
	registry.Register(commands{terminal: host})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "sandbox",
			Aliases:     []string{"backends"},
			Usage:       "[@profile] [status | list | use <place> | <place>]",
			Help:        "View or switch the command execution environment",
			Run:         c.sandbox,
			Values:      c.values,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("sandbox"),
		},
	}
}

func (c commands) sandbox(ctx context.Context, call *slash.Call) (string, error) {
	named, rest := profile.Split(call.Argument)
	cfg := call.Config
	if named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg = reached
	}
	words := strings.Fields(strings.TrimSpace(rest))
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	switch {
	case len(words) == 0:
		call.Open(slash.OpenView("sandbox").WithArgument(strings.TrimSpace(call.Argument)))
		return c.summary(cfg, call.Cwd), nil
	case (first == "status" || first == "list") && len(words) == 1:
		return c.summary(cfg, call.Cwd), nil
	case first == "use" && len(words) == 2:
		return c.use(ctx, call, cfg, words[1])
	case first == "use":
		return "", errors.New("Usage: /sandbox [@profile] use <place>.")
	case len(words) == 1:
		return c.use(ctx, call, cfg, words[0])
	default:
		return "", errors.New("Usage: /sandbox [@profile] [status | list | use <place>].")
	}
}

func (c commands) use(ctx context.Context, call *slash.Call, cfg *config.Config, target string) (string, error) {
	if _, hosted := terminal.Hosted(cfg); hosted {
		return "", errors.New("Hosted profiles run commands in their managed sandbox and cannot switch environments.")
	}
	if !surface.IsLocal(call.Platform) {
		return "", errors.New("Only one of icebath's own clients can switch where commands run, not a chat app.")
	}
	if why := tools.GuardOf(ctx); why != "" {
		return "", errors.New("Cannot switch command environments here. " + strs.Full(why))
	}
	note, _, err := c.terminal.Use(cfg, target, call.Cwd)
	if err != nil {
		return "", fmt.Errorf("Could not switch command environment: %s", strs.Full(err.Error()))
	}
	return note, nil
}

func (c commands) summary(cfg *config.Config, dir string) string {
	places := c.terminal.Places(cfg, dir)
	if len(places) == 0 {
		return "No command environments are registered."
	}
	var out strings.Builder
	out.WriteString("Command environments:\n")
	for _, place := range places {
		mark := ""
		if place.Selected {
			mark = " [active]"
		}
		line := fmt.Sprintf("- %s (%s)%s: %s", place.Backend.Title, place.Backend.Name, mark, place.State)
		if place.Why != "" {
			line += " (" + strings.TrimSuffix(place.Why, ".") + ")"
		}
		out.WriteString(line + "\n")
	}
	if holder := c.terminal.Holder(cfg); holder != "" {
		fmt.Fprintf(&out, "Environment variable %s currently overrides the configured environment.\n", holder)
	}
	return strings.TrimRight(out.String(), "\n")
}

func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Config == nil {
		return nil
	}
	places := func() []slash.Value {
		backends := c.terminal.Of(ask.Config)
		out := make([]slash.Value, 0, len(backends))
		for _, b := range backends {
			out = append(out, slash.Value{Text: b.Name, About: cmp.Or(b.Title, b.About)})
		}
		return out
	}
	switch len(ask.Words) {
	case 0:
		return append([]slash.Value{
			{Text: "status", About: "Show command environment status"},
			{Text: "list", About: "List available command environments"},
			{Text: "use", About: "Switch the active command environment"},
		}, places()...)
	case 1:
		if strings.EqualFold(ask.Words[0], "use") {
			return places()
		}
	}
	return nil
}
