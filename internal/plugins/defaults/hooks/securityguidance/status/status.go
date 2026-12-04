package status

import (
	"context"
	"strings"

	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	guidance *guidance.Guidance
}

func Register(registry *status.Registry, g *guidance.Guidance) {
	registry.Register(report{guidance: g})
}

// Words of each mode, as the report says them
var modes = map[string]string{guidance.Warn: "Warns", guidance.First: "Refuses the first write", guidance.Block: "Refuses"}

// Security guidance among what keeps the installation safe: on or off and what it does at every depth. The patterns left out, the
// variables that override the settings and the matches since icebath started in the full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Security guidance", Value: modes[guidance.Mode(cfg)] + " of dangerous code the agent writes", Mark: status.Good}
	if !guidance.On(cfg) {
		row.Value, row.Mark = "Off, nothing warns of dangerous code the agent writes", status.Off
	}
	if over := guidance.Overrides(cfg); len(over) > 0 {
		row.Notes = append(row.Notes, strs.Capital(strs.And(over))+" in the profile's environment.")
	}
	if ask.Depth != status.Brief {
		off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
		row.Rows = append(row.Rows, status.Row{Label: "Patterns", Value: strs.Number(float64(len(guidance.Rules)-len(off))) + " of " +
			strs.Number(float64(len(guidance.Rules))) + " warn"})
		if len(off) > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Left out", Value: strings.Join(off, ", ")})
		}
		counts := map[string]int{}
		for _, t := range r.guidance.Tallies() {
			counts[t.Outcome] += t.Count
		}
		row.Rows = append(row.Rows, status.Row{Label: "Since icebath started", Value: "Warned " + strs.Number(float64(counts[guidance.Warned])) +
			", refused " + strs.Number(float64(counts[guidance.Refused]))})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
