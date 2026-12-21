package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "/nemorelay [status | on | off | plugins | keep <plugin> | run <plugin> | restart | reinstall | log]"

// switchLimit is the maximum time allowed for enabling or installing the runtime.
const switchLimit = 90 * time.Minute

type commands struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
}

func Register(registry *slash.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	registry.Register(commands{config: cfg, runtimes: rt})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: nemorelayconfig.Name, UiAction: slash.OpenView(nemorelayconfig.Name), Usage: strings.TrimPrefix(usage, "/nemorelay "),
		Help: "Inspect NeMo Relay status, toggle it, disable plugins, or view its log", Run: c.run}}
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
		return "Usage: " + usage + "\nShow NeMo Relay status for this profile. 'on' installs and starts the runtime, 'off' stops it, 'plugins' lists configured plugins and diagnostics, 'keep' and 'run' disable or re-enable a plugin, 'restart' restarts the runtime, 'reinstall' reprovisions it from pinned versions, and 'log' prints recent log lines. Plugins are third-party code that can read and modify every prompt, reply, and tool call.", nil
	}
	takes := map[string]bool{"keep": true, "run": true}
	if takes[verb] && len(words) != 2 {
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" requires one plugin kind or dynamic plugin ID."))
	}
	if !takes[verb] && len(words) > 1 {
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" takes no arguments."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && verb != "plugins" && verb != "log" && !access.Local(call.Platform) {
		return "", errors.New("NeMo Relay plugin settings can only be changed locally. Use /nemorelay in icebath on the host machine.")
	}
	// Plugins are third-party code that reads and changes every prompt, reply and tool call, so what lets one run is refused to a sender
	// who may not lower a protection (tools.GuardOf), as NemoRelayService refuses it. Turning off, keeping a plugin out and restarting
	// are always allowed.
	if why := tools.GuardOf(ctx); why != "" && (verb == "on" || verb == "run" || verb == "reinstall") {
		return "", errors.New("/nemorelay " + verb + " lets third-party plugins run, so it was not run. " + why)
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
			return "NeMo Relay is disabled for this profile. Its runtime stopped, and sessions will proceed without its plugins.", nil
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
			return "Plugin " + kind + " is disabled for this profile. NeMo Relay will restart without it and reject any runtime that loads it.", nil
		}
		return "Plugin " + kind + " is enabled for this profile per the plugins file. NeMo Relay will restart with it.", nil
	case "restart":
		h := c.runtimes.Of(profile)
		if h == nil {
			return "", errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on.")
		}
		if err := h.Restart(ctx); err != nil {
			return "", err
		}
		return "Restarted the NeMo Relay runtime. " + runtimes.Plugged(h.Standing().Plugins), nil
	case "reinstall":
		ctx, cancel := context.WithTimeout(ctx, switchLimit)
		defer cancel()
		var lines []string
		if err := c.runtimes.Reinstall(ctx, profile, func(line string) { lines = append(lines, line) }); err != nil {
			return "", err
		}
		return strings.Join(append(lines, "Reinstalled the NeMo Relay runtime."), "\n"), nil
	case "log":
		// Gate remote log access through the profile's log sharing configuration.
		local := access.Local(call.Platform)
		if !local && profile.GetString(logsconfig.Chats) == logsconfig.Nobody {
			return "", errors.New("Logs can only be read locally on the host machine. Enable remote log access under Logs in /settings to allow command admins to view them.")
		}
		if !local && call.Commands != nil {
			return "", errors.New("Only command admins can view logs from chat.")
		}
		path, text, err := runtimes.Log(profile, 40)
		if err != nil {
			return "", err
		}
		if text == "" {
			return "The NeMo Relay runtime has not written to its log at " + path + " yet.", nil
		}
		if !local {
			text = redact.Shared(text)
		}
		return "Last lines of " + path + ":\n" + text, nil
	}
	return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, "Unknown subcommand: "+verb+"."))
}

// said formats the profile's NeMo Relay status summary.
func (c commands) said(cfg *config.Config) string {
	if !runtimes.On(cfg) {
		return "NeMo Relay is disabled for this profile. Enable it with /nemorelay on (which installs the runtime first). Plugins are third-party code that can read and modify every prompt, reply, and tool call."
	}
	h := c.runtimes.Of(cfg)
	if h == nil {
		return "NeMo Relay is enabled for this profile, and icebath is shutting down."
	}
	standing := h.Standing()
	var lines []string
	switch standing.Phase {
	case runtimes.Running:
		lines = append(lines, fmt.Sprintf("NeMo Relay %s is running for this profile on Python %s. %s", standing.Relay, standing.Python,
			runtimes.Plugged(standing.Plugins)))
	case runtimes.Installing:
		lines = append(lines, "NeMo Relay is enabled for this profile; the runtime is installing.")
	case runtimes.Starting:
		lines = append(lines, "NeMo Relay is enabled for this profile; the runtime is starting.")
	case runtimes.Waiting:
		lines = append(lines, "NeMo Relay is enabled for this profile, but the runtime exited and will restart shortly: "+strs.Full(standing.Why))
	case runtimes.Broken:
		lines = append(lines, "NeMo Relay is enabled for this profile, but the runtime failed to start: "+strs.Full(standing.Why))
	default:
		lines = append(lines, "NeMo Relay is enabled for this profile. Its runtime will start on the next message.")
	}
	lines = append(lines, "Plugins file: "+runtimes.PluginsFile(cfg))
	if standing.Stale {
		lines = append(lines, "The plugins file or disabled plugin list changed since startup. Run /nemorelay restart to apply.")
	}
	if counts := standing.Counts; counts.Tools+counts.Models+counts.Streams > 0 {
		lines = append(lines, fmt.Sprintf("Since startup: %s and %s processed, %s refused by plugins, %s fell back.",
			strs.Count(counts.Tools, "tool call"), strs.Count(counts.Models+counts.Streams, "model request"), strs.Count(counts.Refusals, "call"),
			strs.Count(counts.Fallbacks, "call")))
	}
	if n := len(standing.Failures); n > 0 {
		last := standing.Failures[n-1]
		lines = append(lines, "Last error at "+last.At.Format(time.DateTime)+": "+strs.Full(last.What))
	}
	return strings.Join(lines, "\n")
}

// held maps bridge plugin states to short display labels, built on first use.
var held = sync.OnceValue(func() map[string]string {
	return map[string]string{bridge.HeldLoaded: "on", bridge.HeldKeptOff: "disabled", bridge.HeldRefused: "loaded while disabled",
		bridge.HeldOff: "disabled in file", bridge.HeldUnselected: "not selected", bridge.HeldFailed: "failed"}
})

// plugins formats the profile's plugins file status and validation results.
func (c commands) plugins(ctx context.Context, cfg *config.Config) (string, error) {
	file := runtimes.PluginsFile(cfg)
	if !runtimes.On(cfg) {
		return "NeMo Relay is disabled for this profile. Plugins file: " + file + ".", nil
	}
	validated, err := c.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		return "", err
	}
	lines := []string{"Plugins file: " + file}
	states := held()
	for _, plugin := range validated.Plugins {
		name := plugin.Name
		if plugin.Dynamic {
			name += " (" + plugin.Kind + ")"
		}
		state := states[plugin.State]
		if plugin.Failure != "" {
			state += ": " + plugin.Failure
		}
		lines = append(lines, "- "+name+": "+state)
	}
	if h := c.runtimes.Of(cfg); h != nil && h.Standing().Stale {
		lines = append(lines, "The plugins file or disabled plugin list changed since startup. Run /nemorelay restart to apply.")
	}
	if len(lines) == 1 {
		lines = append(lines, "No plugins are configured; NeMo Relay will record session scopes only.")
	}
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		lines = append(lines, strs.Capital(diagnostic.Level)+": "+strs.Full(diagnostic.Message))
	}
	return strings.Join(lines, "\n"), nil
}
