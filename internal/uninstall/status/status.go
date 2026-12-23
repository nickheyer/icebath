package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	uninstall *uninstall.Uninstall
}

func Register(host *status.Status, un *uninstall.Uninstall) {
	host.Register(report{uninstall: un})
}

// Sections reports remaining items from the last uninstall, or nil if none remain.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	record, left, ok := r.uninstall.Remaining(ctx)
	if !ok || len(left) == 0 {
		return nil
	}
	row := status.Row{Label: "Uninstall", Value: strs.Count(len(left), "item") + " left on " + record.At.Local().Format("2 Jan 2006 15:04"),
		Mark: status.Warn, Notes: []string{"/doctor fix uninstall.leftovers removes them."}}
	if ask.Depth != status.Brief {
		for _, l := range left {
			row.Rows = append(row.Rows, status.Row{Label: l.Title, Value: l.Where, Notes: []string{strs.Full(l.Why)}})
		}
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
