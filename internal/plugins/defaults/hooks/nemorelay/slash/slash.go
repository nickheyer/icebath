package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "/nemorelay [status | on | off | plugins | keep <plugin> | run <plugin> | restart | reinstall | log]"

// Longest a switch or an install of the runtime may take
const switchLimit = 90 * time.Minute

type commands struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
}

func Register(registry *slash.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	registry.Register(commands{config: cfg, runtimes: rt})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: nemorelayconfig.Name, Usage: strings.TrimPrefix(usage, "/nemorelay "),
		Help: "See how NeMo Relay runs your plugins, turn it on or off, keep a plugin off and read its log", Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	verb := "status"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return "Usage: " + usage + "\nWith nothing after it, /nemorelay says how NeMo Relay runs for this profile. on installs its runtime when " +
			"it is not installed and starts it with your plugins, off stops it, plugins lists them and what NeMo Relay finds of your plugins " +
			"file, keep and run keep a plugin of the file off for this profile or let it run again, restart starts the runtime again, " +
			"reinstall installs it again from its pins, and log shows the end of its log. Its plugins are code you choose that sees every " +
			"prompt, reply and tool call and can change them.", nil
	}
	takes := map[string]bool{"keep": true, "run": true}
	if takes[verb] && len(words) != 2 {
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" takes one plugin of the file: a kind, or a dynamic plugin's id."))
	}
	if !takes[verb] && len(words) > 1 {
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" takes nothing after it."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && verb != "plugins" && verb != "log" && !access.Local(call.Platform) {
		return "", errors.New("Which plugins see the sessions of this profile is decided at this computer. Turn NeMo Relay on or off and " +
			"change its plugins with /nemorelay in icebath.")
	}
	switch verb {
	case "status", "show":
		return c.said(profile), nil
	case "on", "off":
		ctx, cancel := context.WithTimeout(ctx, switchLimit)
		defer cancel()
		var lines []string
		if err := c.runtimes.Switch(ctx, profile, verb == "on", func(line string) { lines = append(lines, line) }); err != nil {
			return "", err
		}
		if verb == "off" {
			return "NeMo Relay is off for this profile. Its runtime stopped, and sessions go on without its plugins.", nil
		}
		return strings.Join(lines, "\n"), nil
	case "plugins":
		return c.plugins(ctx, profile)
	case "keep", "run":
		kind := words[1].Text
		if err := runtimes.Keep(profile, kind, verb == "keep"); err != nil {
			return "", err
		}
		if verb == "keep" {
			return "The plugin " + kind + " stays off for this profile. NeMo Relay starts again without it, and refuses to run while it " +
				"holds it all the same.", nil
		}
		return "The plugin " + kind + " runs for this profile again as the plugins file sets it. NeMo Relay starts again with it.", nil
	case "restart":
		h := c.runtimes.Of(profile)
		if h == nil {
			return "", errors.New("NeMo Relay is off for this profile. Turn it on with /nemorelay on.")
		}
		if err := h.Restart(ctx); err != nil {
			return "", err
		}
		return "The NeMo Relay runtime started again. " + runtimes.Plugged(h.Standing().Plugins), nil
	case "reinstall":
		ctx, cancel := context.WithTimeout(ctx, switchLimit)
		defer cancel()
		var lines []string
		if err := c.runtimes.Reinstall(ctx, profile, func(line string) { lines = append(lines, line) }); err != nil {
			return "", err
		}
		return strings.Join(append(lines, "Installed the NeMo Relay runtime again."), "\n"), nil
	case "log":
		// The runtime's log is one of the profile's logs, read from a chat app as the logs' own settings let them be read there
		local := access.Local(call.Platform)
		if !local && profile.GetString(logsconfig.Chats) == logsconfig.Nobody {
			return "", errors.New("Logs can only be read in the terminal app on icebath's own computer. Read from other places under Logs in " +
				"/settings lets the command admins read them here.")
		}
		if !local && call.Commands != nil {
			return "", errors.New("Only the command admins may read the logs here.")
		}
		path, text, err := runtimes.Log(profile, 40)
		if err != nil {
			return "", err
		}
		if text == "" {
			return "The NeMo Relay runtime wrote nothing to its log at " + path + " yet.", nil
		}
		if !local {
			text = redact.Shared(text)
		}
		return "The end of " + path + ":\n" + text, nil
	}
	return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, "/nemorelay does not know "+verb+"."))
}

// How NeMo Relay runs for the profile, as lines a session reads
func (c commands) said(cfg *config.Config) string {
	if !runtimes.On(cfg) {
		return "NeMo Relay is off for this profile. Turn it on with /nemorelay on, which installs its runtime first. Its plugins are code you " +
			"choose that sees every prompt, reply and tool call and can change them."
	}
	h := c.runtimes.Of(cfg)
	if h == nil {
		return "NeMo Relay is on for this profile, and icebath is ending."
	}
	standing := h.Standing()
	var lines []string
	switch standing.Phase {
	case runtimes.Running:
		lines = append(lines, fmt.Sprintf("NeMo Relay %s runs for this profile on Python %s. %s", standing.Relay, standing.Python,
			runtimes.Plugged(standing.Plugins)))
	case runtimes.Installing:
		lines = append(lines, "NeMo Relay is on for this profile, and its runtime is being installed.")
	case runtimes.Starting:
		lines = append(lines, "NeMo Relay is on for this profile, and its runtime is starting.")
	case runtimes.Waiting:
		lines = append(lines, "NeMo Relay is on for this profile, and its runtime ended. It starts again shortly: "+strs.Full(standing.Why))
	case runtimes.Broken:
		lines = append(lines, "NeMo Relay is on for this profile, and its runtime can't start: "+strs.Full(standing.Why))
	default:
		lines = append(lines, "NeMo Relay is on for this profile. Its runtime starts with the next message.")
	}
	lines = append(lines, "Plugins file: "+runtimes.PluginsFile(cfg))
	if standing.Stale {
		lines = append(lines, "The plugins file or the plugins kept off changed since it started. Start it again with /nemorelay restart "+
			"to apply them.")
	}
	if counts := standing.Counts; counts.Tools+counts.Models+counts.Streams > 0 {
		lines = append(lines, fmt.Sprintf("Since icebath started: %s and %s went through it, %s refused by a plugin, %s without it.",
			strs.Count(counts.Tools, "tool call"), strs.Count(counts.Models+counts.Streams, "model request"), strs.Count(counts.Refusals, "call"),
			strs.Count(counts.Fallbacks, "call")))
	}
	if n := len(standing.Failures); n > 0 {
		last := standing.Failures[n-1]
		lines = append(lines, "Last problem, at "+last.At.Format(time.DateTime)+": "+strs.Full(last.What))
	}
	return strings.Join(lines, "\n")
}

// Words of how the runtime holds a plugin, or would by a reading of the file
var held = map[string]string{bridge.HeldLoaded: "on", bridge.HeldKeptOff: "kept off here", bridge.HeldRefused: "loaded although kept off",
	bridge.HeldOff: "off in the file", bridge.HeldUnselected: "not selected", bridge.HeldFailed: "failed"}

// The plugins of the profile's file and what NeMo Relay finds of it
func (c commands) plugins(ctx context.Context, cfg *config.Config) (string, error) {
	file := runtimes.PluginsFile(cfg)
	if !runtimes.On(cfg) {
		return "NeMo Relay is off for this profile, so it reads no plugins. Its plugins file is " + file + ".", nil
	}
	validated, err := c.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		return "", err
	}
	lines := []string{"Plugins file: " + file}
	for _, plugin := range validated.Plugins {
		name := plugin.Name
		if plugin.Dynamic {
			name += " (" + plugin.Kind + ")"
		}
		state := held[plugin.State]
		if plugin.Failure != "" {
			state += ": " + plugin.Failure
		}
		lines = append(lines, "- "+name+": "+state)
	}
	if h := c.runtimes.Of(cfg); h != nil && h.Standing().Stale {
		lines = append(lines, "The plugins file or the plugins kept off changed since NeMo Relay started. Start it again with /nemorelay "+
			"restart to apply them.")
	}
	if len(lines) == 1 {
		lines = append(lines, "No plugin is set up, so NeMo Relay records the scopes of sessions alone.")
	}
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		lines = append(lines, strs.Capital(diagnostic.Level)+": "+strs.Full(diagnostic.Message))
	}
	return strings.Join(lines, "\n"), nil
}
