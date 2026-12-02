package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	pause *pause.Pause
}

func Register(host *status.Status, ps *pause.Pause) {
	host.Register(report{pause: ps})
}

// The emergency stop at every depth, as icebath itself stands: whether a stop holds the profile, by whom, since when and why; in the full
// report every stop in force and what each feature holds while one does
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	row := status.Row{Label: "Emergency stop", Value: "Not paused", Mark: status.Off}
	if stop, held := r.pause.Paused(ask.Config.Profile()); held {
		row.Value, row.Mark = strs.Capital(stop.Scope())+" is paused", status.Warn
		if since := stop.Since(); since != "" {
			row.Value += " " + since
		}
		row.Notes = []string{"Nothing starts on its own and no message of a chat app is passed on. /unpause lifts it."}
	}
	if ask.Depth != status.Brief {
		for _, stop := range r.pause.Stops() {
			row.Rows = append(row.Rows, status.Row{Label: strs.Capital(stop.Scope()), Value: "Paused " + stop.Since(), Mark: status.Warn})
		}
		for _, hold := range r.pause.Holds(ask.Config) {
			held := status.Row{Label: hold.Title, Value: hold.Resume}
			if hold.Waiting > 0 {
				held.Value = strs.Number(float64(hold.Waiting)) + " waiting. " + hold.Resume
			}
			row.Rows = append(row.Rows, held)
		}
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
