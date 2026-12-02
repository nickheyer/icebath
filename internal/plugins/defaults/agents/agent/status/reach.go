package status

import (
	"fmt"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a reply of the model with nothing in it is asked again: three times, once alone from Retry cost limit with the guard on
func silentRow(cfg *config.Config) status.Row {
	if !cfg.GetBool(agentconfig.EmptyGuard) {
		return status.Row{Label: "Silent replies", Value: "Asked again three times, unguarded", Mark: status.Off}
	}
	limit := cast.ToFloat64(cfg.Get(agentconfig.EmptyThreshold))
	if limit <= 0 {
		limit = 0.25
	}
	return status.Row{Label: "Silent replies", Value: fmt.Sprintf("Asked again three times, once alone from $%.2f a try", limit)}
}

// How far /model reaches when told nothing, and the models picked for one reply in the sessions open now
func reachRow(cfg *config.Config, picked []server.Picked) status.Row {
	row := status.Row{Label: "Model switches", Value: "Kept to the chat"}
	if cfg.GetBool(agentconfig.SaveSwitches) {
		row.Value = "Saved to the profile"
	}
	if len(picked) > 0 {
		row.Value += ", " + strs.Count(len(picked), "model") + " picked for one reply"
	}
	for _, p := range picked {
		value := p.Model + " for the next reply"
		if p.Running {
			value = p.Model + " for the reply running"
		}
		row.Rows = append(row.Rows, status.Row{Label: p.Session, Value: value})
	}
	return row
}
