package status

import (
	"context"
	"strings"
	"sync"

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

// modes maps response mode constants to short status labels, built on first use.
var modes = sync.OnceValue(func() map[string]string {
	return map[string]string{guidance.Warn: "Warns", guidance.First: "Blocks first write", guidance.Block: "Blocks"}
})

// Sections builds the Security guidance status section at brief or full depth.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Security guidance", Value: modes()[guidance.Mode(cfg)] + " on dangerous agent writes", Mark: status.Good}
	if !guidance.On(cfg) {
		row.Value, row.Mark = "Off, dangerous agent writes are not flagged", status.Off
	}
	if over := guidance.Overrides(cfg); len(over) > 0 {
		row.Notes = append(row.Notes, strs.Capital(strs.And(over))+" in the profile's environment.")
	}
	if ask.Depth != status.Brief {
		off := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
		row.Rows = append(row.Rows, status.Row{Label: "Patterns", Value: strs.Number(float64(len(guidance.Rules)-len(off))) + " of " +
			strs.Number(float64(len(guidance.Rules))) + " enabled"})
		if len(off) > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Disabled", Value: strings.Join(off, ", ")})
		}
		counts := map[string]int{}
		for _, t := range r.guidance.Tallies() {
			counts[t.Outcome] += t.Count
		}
		row.Rows = append(row.Rows, status.Row{Label: "Since startup", Value: "Warned " + strs.Number(float64(counts[guidance.Warned])) +
			", blocked " + strs.Number(float64(counts[guidance.Refused]))})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
