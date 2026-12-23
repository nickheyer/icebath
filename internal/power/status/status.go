package status

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/power"
	powerconfig "github.com/lotekrelay/icebath/v2/internal/power/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct{}

// Register adds the battery status section.
func Register(host *status.Status) {
	host.Register(report{})
}

// Sections returns the battery policy and any tasks currently waiting for AC power.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	if _, has := proc.ReadBattery(); !has {
		return nil
	}
	var kinds []string
	for _, kind := range ask.Config.GetStringSlice(powerconfig.Waits) {
		kinds = append(kinds, strings.ToLower(power.Title(kind)))
	}
	row := status.Row{Label: "On battery", Value: "Background tasks run on battery", Mark: status.Off}
	if len(kinds) > 0 {
		row = status.Row{Label: "On battery", Value: strs.Capital(strs.And(kinds)) + " wait for AC power", Mark: status.Good}
	}
	for _, w := range power.Waiting(ask.Config) {
		row.Rows = append(row.Rows, status.Row{Label: w.What, Value: "Waiting for " + strs.Rounded(time.Since(w.Since)),
			Mark: status.Warn, Notes: []string{w.Why}})
	}
	return []status.Section{{Name: status.Computer, Rows: []status.Row{row}}}
}
