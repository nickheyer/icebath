package status

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	runtimes *runtimes.Runtimes
}

func Register(registry *status.Registry, rt *runtimes.Runtimes) {
	registry.Register(report{runtimes: rt})
}

// Sections builds the NeMo Relay status section at brief or full depth.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	on := runtimes.On(ask.Config)
	if !on {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "NeMo Relay", Value: "Off", Mark: status.Off}}}}
	}
	row := status.Row{Label: "NeMo Relay"}
	h := r.runtimes.Of(ask.Config)
	var standing runtimes.Standing
	if h != nil {
		standing = h.Standing()
	}
	switch standing.Phase {
	case runtimes.Running:
		row.Value, row.Mark = "On, "+runtimes.Plugged(standing.Plugins), status.Good
		if standing.Plugins.State == bridge.Failed || standing.Plugins.State == bridge.Foreign {
			row.Mark = status.Warn
		}
	case runtimes.Broken:
		row.Value, row.Mark = "On, runtime failed to start", status.Bad
		row.Notes = append(row.Notes, strs.Full(standing.Why))
	case runtimes.Waiting:
		row.Value, row.Mark = "On, runtime will restart shortly", status.Warn
		row.Notes = append(row.Notes, strs.Full(standing.Why))
	case runtimes.Installing:
		row.Value, row.Mark = "On, installing runtime", status.Warn
	case runtimes.Starting:
		row.Value, row.Mark = "On, starting runtime", status.Warn
	default:
		row.Value, row.Mark = "On, runtime starts on next session", status.Plain
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
	}
	installed, _ := r.runtimes.Installed()
	row.Rows = append(row.Rows, status.Row{Label: "Runtime", Value: shown(installed, standing)},
		status.Row{Label: "Plugins file", Value: runtimes.PluginsFile(ask.Config)})
	labels, signs := held(), marks()
	for _, plugin := range standing.Plugins.Plugins {
		value, mark := labels[plugin.State], signs[plugin.State]
		if plugin.Failure != "" {
			value += ": " + plugin.Failure
		}
		row.Rows = append(row.Rows, status.Row{Label: "Plugin " + plugin.Name, Value: value, Mark: mark})
	}
	if standing.Stale {
		row.Notes = append(row.Notes, "The plugins file or disabled plugin list changed since startup. Run /nemorelay restart to apply.")
	}
	if standing.Phase == runtimes.Running {
		counts := standing.Counts
		row.Rows = append(row.Rows, status.Row{Label: "Since startup", Value: fmt.Sprintf("%s, %s, %s, %s, %s",
			strs.Count(counts.Tools, "tool call"), strs.Count(counts.Models+counts.Streams, "model request"), strs.Count(counts.Refusals, "refusal"),
			strs.Count(counts.Fallbacks, "fallback"), strs.Count(counts.Exits, "exit"))})
	}
	if n := len(standing.Failures); n > 0 {
		last := standing.Failures[n-1]
		row.Notes = append(row.Notes, strs.Full(last.What)+" ("+last.At.Format(time.DateTime)+")")
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}

// held and marks map bridge plugin states to status labels and marks, built on first use.
var (
	held = sync.OnceValue(func() map[string]string {
		return map[string]string{bridge.HeldLoaded: "Loaded", bridge.HeldKeptOff: "Disabled", bridge.HeldRefused: "Loaded while disabled",
			bridge.HeldOff: "Disabled in file", bridge.HeldUnselected: "Not selected", bridge.HeldFailed: "Failed"}
	})
	marks = sync.OnceValue(func() map[string]status.Mark {
		return map[string]status.Mark{bridge.HeldLoaded: status.Good, bridge.HeldKeptOff: status.Off, bridge.HeldRefused: status.Bad,
			bridge.HeldOff: status.Off, bridge.HeldUnselected: status.Off, bridge.HeldFailed: status.Bad}
	})
)

// shown formats the runtime installation and process status.
func shown(installed packages.Standing, standing runtimes.Standing) string {
	switch {
	case standing.Relay != "":
		return fmt.Sprintf("NeMo Relay %s on Python %s, process %d", standing.Relay, standing.Python, standing.PID)
	case installed == packages.Current || installed == packages.Outdated:
		return "Installed, not running"
	case installed == packages.Broken:
		return "Installed, failed to run"
	case installed == packages.Unsupported:
		return "Unsupported on this machine"
	}
	return "Not installed"
}

// Logs returns the NeMo Relay runtime log for debug reports.
func (report) Logs(cfg *config.Config) []status.Log {
	return []status.Log{{Title: "NeMo Relay", Path: runtimes.LogPath(cfg)}}
}
