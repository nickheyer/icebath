package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	uninstall *uninstall.Uninstall
}

func Register(host *status.Status, un *uninstall.Uninstall) {
	host.Register(report{uninstall: un})
}

// Sections reports what the last uninstall left behind that is still on this computer: the item count and date in the brief report, and
// each item with its place and reason in the full report. It reports nothing when nothing was left.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	record, left, ok := r.uninstall.Remaining(ctx)
	if !ok || len(left) == 0 {
		return nil
	}
	row := status.Row{Label: "Uninstall", Value: strs.Count(len(left), "item") + " left on " + record.At.Local().Format("2 Jan 2006 15:04"),
		Mark: status.Warn, Notes: []string{"/doctor uninstall removes them."}}
	if ask.Depth != status.Brief {
		for _, l := range left {
			row.Rows = append(row.Rows, status.Row{Label: l.Title, Value: l.Where, Notes: []string{strs.Full(l.Why)}})
		}
	}
	return []status.Section{{Name: status.Icebath, Rows: []status.Row{row}}}
}
