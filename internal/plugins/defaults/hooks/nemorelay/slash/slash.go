package slash

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "/nemorelay [status | on | off | plugins | keep <plugin> | run <plugin> | restart | reinstall | log [<lines>]]"

// switchLimit is the maximum time allowed for enabling or installing the runtime.
const switchLimit = 90 * time.Minute

// Log lines /nemorelay log prints when it names no count, and the most it prints.
const (
	logLines = 40
	logMost  = 1000
)

type commands struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
}

func Register(registry *slash.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	registry.Register(commands{config: cfg, runtimes: rt})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: nemorelayconfig.Name, UiAction: slash.OpenView(nemorelayconfig.Name), Usage: strings.TrimPrefix(usage, "/nemorelay "),
		Help: "Show NeMo Relay status, turn it on or off, disable or enable plugins, restart or reinstall it, or read its log", Run: c.run,
		Values: c.values}}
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
		return "Usage: " + usage + "\nShow NeMo Relay status for this profile. 'on' installs and starts the runtime, 'off' stops it, " +
			"'plugins' lists the plugins of the plugins file with the runtime's findings, 'keep' disables a plugin for this profile and 'run' " +
			"enables it again, 'restart' restarts the runtime, 'reinstall' installs it again from pinned versions, and 'log' prints the last " +
			"lines of its log, 40 unless you give a number. " + runtimes.Warning, nil
	}
	switch {
	case (verb == "keep" || verb == "run") && len(words) != 2:
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" takes the plugin name /nemorelay plugins lists: its "+
			"component kind or its dynamic plugin ID."))
	case verb == "log" && len(words) > 2:
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, "log takes at most a number of lines."))
	case verb != "keep" && verb != "run" && verb != "log" && len(words) > 1:
		return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, verb+" takes no arguments."))
	}
	profile := c.config.In(call.Config.Profile())
	if verb != "status" && verb != "show" && verb != "plugins" && verb != "log" && !access.Local(call.Platform) {
		return "", errors.New("Only a person at an icebath client can change NeMo Relay, so /nemorelay " + verb + " was not run here.")
	}
	// Plugins are third-party code that reads and changes every prompt, reply and tool call, so what lets one run is refused to a sender
	// who may not lower a protection (tools.GuardOf), as NemoRelayService refuses it. Turning off, keeping a plugin out and restarting
	// are always allowed.
	if why := tools.GuardOf(ctx); why != "" && (verb == "on" || verb == "run" || verb == "reinstall") {
		return "", errors.New("/nemorelay " + verb + " lets third-party plugins run, so it was not run. " + why)
	}
	switch verb {
	case "status", "show":
		return runtimes.Said(profile, c.runtimes.Snapshot(profile.Profile())), nil
	case "on", "off":
		ctx, cancel := context.WithTimeout(ctx, switchLimit)
		defer cancel()
		var lines []string
		if err := c.runtimes.Switch(ctx, profile, verb == "on", func(line string) { lines = append(lines, line) }); err != nil {
			return "", err
		}
		if verb == "off" {
			return runtimes.SwitchedOff, nil
		}
		return strings.Join(lines, "\n"), nil
	case "plugins":
		return c.plugins(ctx, profile)
	case "keep":
		name := words[1].Text
		if err := runtimes.Keep(profile, name, true); err != nil {
			return "", err
		}
		return runtimes.Kept(name, true), nil
	case "run":
		name := words[1].Text
		if err := runtimes.Keep(profile, name, false, c.runtimes.Aliases(profile.Profile(), name)...); err != nil {
			return "", err
		}
		return runtimes.Kept(name, false), nil
	case "restart":
		h := c.runtimes.Of(profile)
		if h == nil {
			return "", errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on.")
		}
		if err := h.Restart(ctx); err != nil {
			return "", err
		}
		return runtimes.Restarted(h.Standing()), nil
	case "reinstall":
		ctx, cancel := context.WithTimeout(ctx, switchLimit)
		defer cancel()
		var lines []string
		if err := c.runtimes.Reinstall(ctx, profile, func(line string) { lines = append(lines, line) }); err != nil {
			return "", err
		}
		return strings.Join(append(lines, "Reinstalled the NeMo Relay runtime."), "\n"), nil
	case "log":
		return c.log(call, profile, words)
	}
	return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, "Unknown action: "+verb+"."))
}

// log prints the last lines of the profile runtime's log, keeping the log to icebath clients unless the profile shares logs with chat
// admins, and masking secrets for a chat.
func (c commands) log(call *slash.Call, profile *config.Config, words []strs.Word) (string, error) {
	lines := logLines
	if len(words) == 2 {
		n, err := strconv.Atoi(words[1].Text)
		if err != nil || n < 1 || n > logMost {
			return slash.Answered("", slash.Wrong(nemorelayconfig.Name, usage, "log takes a number of lines from 1 to "+strconv.Itoa(logMost)+"."))
		}
		lines = n
	}
	local := access.Local(call.Platform)
	if !local && profile.GetString(logsconfig.Chats) == logsconfig.Nobody {
		return "", errors.New("This profile keeps its logs to icebath clients. Set /settings " + logsconfig.Chats + " to Command admins " +
			"to let command admins read them from chat.")
	}
	if !local && call.Commands != nil {
		return "", errors.New("Only command admins can read logs from chat.")
	}
	path, text, err := runtimes.Log(profile, lines)
	if err != nil {
		return "", err
	}
	if text == "" {
		return runtimes.Unwritten(path), nil
	}
	if !local {
		text = redact.Shared(text)
	}
	return "Last lines of " + path + ":\n" + text, nil
}

// plugins formats the profile's plugins file status and validation results.
func (c commands) plugins(ctx context.Context, cfg *config.Config) (string, error) {
	file := runtimes.PluginsFile(cfg)
	off := cfg.GetStringSlice(nemorelayconfig.Off)
	if !runtimes.On(cfg) {
		lines := []string{"NeMo Relay is disabled for this profile. Plugins file: " + file + "."}
		for _, plugin := range runtimes.Listed(nil, off) {
			lines = append(lines, "- "+runtimes.Titled(plugin)+": "+runtimes.HeldSaid(plugin))
		}
		return strings.Join(lines, "\n"), nil
	}
	validated, err := c.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		return "", err
	}
	lines := []string{"Plugins file: " + file}
	for _, plugin := range runtimes.Listed(validated.Plugins, off) {
		lines = append(lines, "- "+runtimes.Titled(plugin)+": "+runtimes.HeldSaid(plugin))
	}
	if len(lines) == 1 {
		lines = append(lines, "No plugins are configured, so NeMo Relay records session scopes only.")
	}
	if h := c.runtimes.Of(cfg); h != nil && h.Standing().Stale {
		lines = append(lines, runtimes.Restarting)
	}
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		lines = append(lines, strs.Capital(diagnostic.Level)+": "+strs.Full(diagnostic.Message))
	}
	return strings.Join(lines, "\n"), nil
}

// values offers the plugins of the profile for the <plugin> of keep and run: the ones that run for keep, the disabled ones for run.
func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	if ask.Hole != "plugin" || ask.Config == nil {
		return nil
	}
	verb := ""
	if len(ask.Words) > 0 {
		verb = strings.ToLower(ask.Words[0])
	}
	cfg := c.config.In(ask.Config.Profile())
	var held []bridge.Held
	if standing := c.runtimes.Snapshot(cfg.Profile()); standing != nil {
		held = standing.Plugins.Plugins
	}
	off := cfg.GetStringSlice(nemorelayconfig.Off)
	var out []slash.Value
	for _, plugin := range runtimes.Listed(held, off) {
		if kept := runtimes.KeptOut(plugin, off); verb == "keep" && kept || verb == "run" && !kept {
			continue
		}
		out = append(out, slash.Value{Text: plugin.Name, About: runtimes.HeldSaid(plugin)})
	}
	return out
}
