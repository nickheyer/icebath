package status

import (
	"context"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
		standings := r.guidance.Standings(cfg)
		active, off := guidance.Counted(standings)
		row.Rows = append(row.Rows, status.Row{Label: "Patterns", Value: strs.Number(float64(active)) + " of " +
			strs.Number(float64(len(standings))) + " check writes"})
		if len(off) > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Disabled", Value: strings.Join(off, ", ")})
		}
		warned, refused := 0, 0
		for _, s := range standings {
			warned += s.Warned
			refused += s.Refused
		}
		row.Rows = append(row.Rows, status.Row{Label: "Since startup", Value: "Warned " + strs.Number(float64(warned)) +
			", blocked " + strs.Number(float64(refused))})
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
