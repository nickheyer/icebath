package status

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// speedRow reports the configured service tier, fast-window duration, and any models currently throttled by their provider.
func speedRow(cfg *config.Config, speed string, slowed []server.Slowed) status.Row {
	row := status.Row{Label: "Speed", Value: provider.SpeedTitle(speed)}
	window := cfg.GetDuration(agentconfig.FastWindow)
	switch {
	case (speed == provider.SpeedAuto || speed == provider.SpeedCold) && window <= 0:
		row.Value, row.Mark = row.Value+", never fast", status.Warn
		row.Notes = []string{"Fast window is 0, so requests use normal speed. Set a duration in /settings agent."}
	case speed == provider.SpeedAuto:
		row.Value += ", fast for " + strs.Span(window) + " after each message"
	case speed == provider.SpeedCold:
		row.Value += ", fast for " + strs.Span(window) + " on a session's first reply"
	}
	for _, s := range slowed {
		row.Mark = status.Warn
		row.Rows = append(row.Rows, status.Row{Label: s.Model, Value: "Fast tier unavailable for this account until " +
			s.Until.Local().Format(time.TimeOnly), Mark: status.Warn})
	}
	return row
}
