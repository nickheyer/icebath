package runtimes

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Warning says what NeMo Relay plugins can do, for a person to read before turning NeMo Relay on and wherever its state shows.
const Warning = "NeMo Relay plugins are third-party code that can read and modify every prompt, reply, and tool call of this profile."

// Restarting tells a person that a restart applies changes to the plugins file or to the plugins the profile keeps out.
const Restarting = "The plugins file or the plugins disabled for this profile changed since NeMo Relay started. Run /nemorelay restart " +
	"to apply them."

// SwitchedOff tells a person that NeMo Relay was turned off for the profile.
const SwitchedOff = "NeMo Relay is disabled for this profile. Its runtime stopped, and sessions go ahead without its plugins."

// phases maps runtime phases to their labels, built on first use.
var phases = sync.OnceValue(func() map[Phase]string {
	return map[Phase]string{Stopped: "Starts with the next message", Installing: "Installing", Starting: "Starting", Running: "Running",
		Waiting: "Waiting to restart", Broken: "Failed to start"}
})

// PhaseSaid returns the label of a runtime phase.
func PhaseSaid(phase Phase) string {
	return phases()[phase]
}

// installs maps Python environment states to their labels, built on first use.
var installs = sync.OnceValue(func() map[packages.Standing]string {
	return map[packages.Standing]string{packages.Absent: "Not installed, installs when NeMo Relay is turned on",
		packages.Current: "Installed at the pinned version", packages.Outdated: "Installed with outdated pins", packages.Broken: "Installed but broken",
		packages.Unsupported: "Unsupported on this computer"}
})

// InstalledSaid returns the label of the runtime's Python environment state.
func InstalledSaid(installed packages.Standing) string {
	return installs()[installed]
}

// Headline returns the short state of NeMo Relay for a person and how it reads at a glance, where on says whether NeMo Relay is on for
// the profile and standing is the standing of its host.
func Headline(on bool, standing Standing) (string, status.Mark) {
	switch {
	case !on:
		return "Off", status.Off
	case standing.Phase == Running && (standing.Plugins.State == bridge.Failed || standing.Plugins.State == bridge.Foreign):
		return "Running, but plugins are inactive", status.Warn
	case standing.Phase == Running:
		return "On", status.Good
	case standing.Phase == Broken:
		return "Enabled, but the runtime cannot start", status.Bad
	case standing.Phase == Stopped || standing.Phase == "":
		return "On, starts with the next message", status.Plain
	}
	return "On, " + strings.ToLower(PhaseSaid(standing.Phase)), status.Warn
}

// Confirm returns the question a client asks before switching NeMo Relay to the other state: turning it on while on is false, or off
// while on is true.
func Confirm(on bool) string {
	if on {
		return "Stop running your NeMo Relay plugins on this profile's sessions?"
	}
	return Warning + " Turning NeMo Relay on installs its runtime first. Turn it on?"
}

// helds maps plugin states to their labels, built on first use.
var helds = sync.OnceValue(func() map[string]string {
	return map[string]string{bridge.HeldLoaded: "Loaded", bridge.HeldKeptOff: "Disabled for this profile",
		bridge.HeldRefused: "Loaded although disabled for this profile, so NeMo Relay is inactive", bridge.HeldOff: "Disabled in the plugins file",
		bridge.HeldUnselected: "Not selected", bridge.HeldFailed: "Failed to load"}
})

// heldMarks maps plugin states to how they read at a glance, built on first use.
var heldMarks = sync.OnceValue(func() map[string]status.Mark {
	return map[string]status.Mark{bridge.HeldLoaded: status.Good, bridge.HeldKeptOff: status.Off, bridge.HeldRefused: status.Bad,
		bridge.HeldOff: status.Off, bridge.HeldUnselected: status.Off, bridge.HeldFailed: status.Bad}
})

// HeldSaid returns the label of a plugin's state, ending with its failure when it failed.
func HeldSaid(plugin bridge.Held) string {
	said := helds()[plugin.State]
	if plugin.Failure != "" {
		said = strings.TrimSpace(said + ": " + plugin.Failure)
	}
	return said
}

// HeldMark returns how a plugin's state reads at a glance.
func HeldMark(plugin bridge.Held) status.Mark {
	return heldMarks()[plugin.State]
}

// Titled returns the name to show for a plugin: its name, followed by its kind in parentheses for a dynamic plugin.
func Titled(plugin bridge.Held) string {
	if plugin.Dynamic && plugin.Kind != "" {
		return plugin.Name + " (" + plugin.Kind + ")"
	}
	return plugin.Name
}

// KeptOut reports whether the profile keeps plugin out, where off is its disabled list. The runtime also marks a dynamic plugin the list
// names by its manifest reference, so the plugin's state counts as well as its name.
func KeptOut(plugin bridge.Held, off []string) bool {
	return slices.Contains(off, plugin.Name) || plugin.State == bridge.HeldKeptOff || plugin.State == bridge.HeldRefused
}

// Listed returns the plugins a runtime resolved, or, before a runtime resolved any, a disabled entry for each plugin in off, the
// profile's disabled list, so the plugins a profile keeps out show and can be let run again while no runtime runs.
func Listed(held []bridge.Held, off []string) []bridge.Held {
	if len(held) > 0 || len(off) == 0 {
		return held
	}
	out := make([]bridge.Held, 0, len(off))
	for _, name := range off {
		out = append(out, bridge.Held{Name: name, Kind: name, State: bridge.HeldKeptOff})
	}
	return out
}

// Snapshot returns the standing of profile's host, or nil when icebath is shutting down and hosts no runtime.
func (r *Runtimes) Snapshot(profile string) *Standing {
	h := r.Host(profile)
	if h == nil {
		return nil
	}
	standing := h.Standing()
	return &standing
}

// Said returns the status summary of NeMo Relay for cfg's profile, one sentence or fact per line, as /nemorelay status answers, where
// standing is the standing of the profile's host, nil when icebath is shutting down.
func Said(cfg *config.Config, standing *Standing) string {
	if !On(cfg) {
		return "NeMo Relay is disabled for this profile. Turn it on with /nemorelay on, which installs the runtime first. " + Warning
	}
	if standing == nil {
		return "NeMo Relay is enabled for this profile, and icebath is shutting down."
	}
	var lines []string
	switch standing.Phase {
	case Running:
		lines = append(lines, fmt.Sprintf("NeMo Relay %s is running for this profile on Python %s. %s", standing.Relay, standing.Python,
			Plugged(standing.Plugins)))
	case Installing:
		lines = append(lines, "NeMo Relay is enabled for this profile, and the runtime is installing.")
	case Starting:
		lines = append(lines, "NeMo Relay is enabled for this profile, and the runtime is starting.")
	case Waiting:
		lines = append(lines, strings.TrimSpace("NeMo Relay is enabled for this profile, but the runtime exited and restarts shortly. "+
			strs.Full(standing.Why)))
	case Broken:
		lines = append(lines, strings.TrimSpace("NeMo Relay is enabled for this profile, but the runtime cannot start. "+strs.Full(standing.Why)))
	default:
		lines = append(lines, "NeMo Relay is enabled for this profile. Its runtime starts with the next message.")
	}
	lines = append(lines, "Plugins file: "+PluginsFile(cfg))
	if standing.Stale {
		lines = append(lines, Restarting)
	}
	if counts := standing.Counts; counts.Tools+counts.Models+counts.Streams > 0 {
		lines = append(lines, fmt.Sprintf("Since icebath started, %s and %s ran through plugins, plugins refused %s, and %s went ahead "+
			"without NeMo Relay.", strs.Count(counts.Tools, "tool call"), strs.Count(counts.Models+counts.Streams, "model request"),
			strs.Count(counts.Refusals, "call"), strs.Count(counts.Fallbacks, "call")))
	}
	if n := len(standing.Failures); n > 0 {
		last := standing.Failures[n-1]
		lines = append(lines, "Last error at "+last.At.Format(time.DateTime)+": "+strs.Full(last.What))
	}
	return strings.Join(lines, "\n")
}

// Kept returns what a person is told after the plugin named name was disabled for the profile, or enabled again when off is false.
func Kept(name string, off bool) string {
	if off {
		return "Plugin " + name + " is disabled for this profile. A running NeMo Relay runtime restarts without it, and a runtime that " +
			"still loads it is refused."
	}
	return "Plugin " + name + " is enabled for this profile as the plugins file sets it. A running NeMo Relay runtime restarts with it."
}

// Restarted returns what a person is told after the runtime restarted with standing.
func Restarted(standing Standing) string {
	return "Restarted the NeMo Relay runtime. " + Plugged(standing.Plugins)
}

// Checked returns what a person is told about a plugins file the runtime validated: saved when Save wrote it, err when it was not
// validated or not saved, followed by each finding the error does not already name.
func Checked(validated bridge.Validated, saved bool, err error) string {
	var said []string
	errored := false
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		errored = errored || diagnostic.Level == "error"
	}
	switch {
	case err != nil:
		said = append(said, strs.Full(err.Error()))
	case saved:
		said = append(said, "Saved the plugins file. NeMo Relay runs with it from the next message.")
	case errored:
		said = append(said, "The plugins file has errors, so saving it would be refused.")
	default:
		said = append(said, "The plugins file is valid.")
	}
	for _, diagnostic := range validated.Report.Config.Diagnostics {
		// Save names the errors in its refusal.
		if err != nil && diagnostic.Level == "error" {
			continue
		}
		said = append(said, strs.Capital(diagnostic.Level)+": "+strs.Full(diagnostic.Message))
	}
	return strings.Join(said, " ")
}

// Unwritten returns what a person is told when the runtime has not written to its log at path yet.
func Unwritten(path string) string {
	return "The NeMo Relay runtime has not written to its log at " + path + " yet."
}
