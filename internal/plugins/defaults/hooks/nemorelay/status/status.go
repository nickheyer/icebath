package status

import (
	"context"
	"fmt"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	var standing runtimes.Standing
	if h := r.runtimes.Of(ask.Config); h != nil {
		standing = h.Standing()
	}
	row := status.Row{Label: "NeMo Relay"}
	row.Value, row.Mark = runtimes.Headline(on, standing)
	if standing.Phase != runtimes.Running && standing.Why != "" {
		row.Notes = append(row.Notes, strs.Full(standing.Why))
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
	}
	installed, _ := r.runtimes.Installed()
	row.Rows = append(row.Rows, status.Row{Label: "Runtime", Value: shown(installed, standing)},
		status.Row{Label: "Plugins file", Value: runtimes.PluginsFile(ask.Config)})
	if standing.Phase == runtimes.Running {
		row.Rows = append(row.Rows, status.Row{Label: "Plugins", Value: runtimes.Plugged(standing.Plugins)})
	}
	for _, plugin := range runtimes.Listed(standing.Plugins.Plugins, ask.Config.GetStringSlice(nemorelayconfig.Off)) {
		row.Rows = append(row.Rows, status.Row{Label: "Plugin " + runtimes.Titled(plugin), Value: runtimes.HeldSaid(plugin),
			Mark: runtimes.HeldMark(plugin)})
	}
	if standing.Stale {
		row.Notes = append(row.Notes, runtimes.Restarting)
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

// shown formats the runtime installation and process status.
func shown(installed packages.Standing, standing runtimes.Standing) string {
	if standing.Relay != "" && standing.PID != 0 {
		return fmt.Sprintf("NeMo Relay %s on Python %s, process %d", standing.Relay, standing.Python, standing.PID)
	}
	return runtimes.InstalledSaid(installed)
}

// Logs returns the NeMo Relay runtime log for debug reports.
func (report) Logs(cfg *config.Config) []status.Log {
	return []status.Log{{Title: "NeMo Relay", Path: runtimes.LogPath(cfg)}}
}
