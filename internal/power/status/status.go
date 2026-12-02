package status

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/power"
	powerconfig "github.com/nickheyer/icebath/v2/internal/power/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct{}

// What background work does on battery, among the rows of this computer
func Register(host *status.Status) {
	host.Register(report{})
}

// In the full report, on a computer with a battery: the kinds of background work that wait for the wall, and each piece of work waiting
// now with since when and why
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
	row := status.Row{Label: "On battery", Value: "Background work runs as on the wall", Mark: status.Off}
	if len(kinds) > 0 {
		row = status.Row{Label: "On battery", Value: strs.Capital(strs.And(kinds)) + " wait for the wall", Mark: status.Good}
	}
	for _, w := range power.Waiting(ask.Config) {
		row.Rows = append(row.Rows, status.Row{Label: w.What, Value: "Waits since " + strs.Rounded(time.Since(w.Since)) + " ago",
			Mark: status.Warn, Notes: []string{w.Why}})
	}
	return []status.Section{{Name: status.Computer, Rows: []status.Row{row}}}
}
