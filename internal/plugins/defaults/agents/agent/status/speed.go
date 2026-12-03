package status

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The speed new sessions ask their model for, with how long automatic and first reply speed stay fast, and the models whose provider refused
// the faster tier in the sessions open now, each until it is asked again
func speedRow(cfg *config.Config, speed string, slowed []server.Slowed) status.Row {
	row := status.Row{Label: "Speed", Value: provider.SpeedTitle(speed)}
	window := cfg.GetDuration(agentconfig.FastWindow)
	switch {
	case (speed == provider.SpeedAuto || speed == provider.SpeedCold) && window <= 0:
		row.Value, row.Mark = row.Value+", never fast", status.Warn
		row.Notes = []string{"Fast window is zero, so requests go at normal speed. Give it a length in /settings agent."}
	case speed == provider.SpeedAuto:
		row.Value += ", fast for " + strs.Span(window) + " after each message"
	case speed == provider.SpeedCold:
		row.Value += ", fast for " + strs.Span(window) + " on the first reply of a session"
	}
	for _, s := range slowed {
		row.Mark = status.Warn
		row.Rows = append(row.Rows, status.Row{Label: s.Model, Value: "Faster tier refused for the account, asked again at " +
			s.Until.Local().Format(time.TimeOnly), Mark: status.Warn})
	}
	return row
}
