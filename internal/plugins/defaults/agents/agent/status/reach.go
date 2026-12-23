package status

import (
	"fmt"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// silentRow reports how empty model replies are retried and the cost threshold for limiting retries.
func silentRow(cfg *config.Config) status.Row {
	if !cfg.GetBool(agentconfig.EmptyGuard) {
		return status.Row{Label: "Silent replies", Value: "Retried up to 3 times, unguarded", Mark: status.Off}
	}
	limit := cast.ToFloat64(cfg.Get(agentconfig.EmptyThreshold))
	return status.Row{Label: "Silent replies", Value: fmt.Sprintf("Retried up to 3 times, or once at $%.2f+ per attempt", limit)}
}

// reachRow reports default /model persistence and any active one-reply model overrides.
func reachRow(cfg *config.Config, picked []server.Picked) status.Row {
	row := status.Row{Label: "Model switches", Value: "Session only"}
	if cfg.GetBool(agentconfig.SaveSwitches) {
		row.Value = "Saved to profile"
	}
	if len(picked) > 0 {
		row.Value += ", " + strs.Count(len(picked), "model") + " selected for one reply"
	}
	for _, p := range picked {
		value := p.Model + " for the next reply"
		if p.Running {
			value = p.Model + " for the active reply"
		}
		row.Rows = append(row.Rows, status.Row{Label: p.Session, Value: value})
	}
	return row
}
