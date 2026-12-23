package checkpoints

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct{}

func registerStatus(registry *status.Registry) {
	registry.Register(report{})
}

// Sections reports checkpoint status, disk usage, and project count for full status output.
func (report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	store := checkpoints.Open(ask.Config)
	row := status.Row{Label: "Checkpoints", Value: "Not taken", Mark: status.Off}
	if store.Enabled() {
		row = status.Row{Label: "Checkpoints", Value: "Taken before the agent changes files"}
	}
	standing := store.Status(ctx)
	if standing.Exists {
		row.Value += ", " + strs.Size(float64(standing.TotalBytes)) + " for " + strs.Count(len(standing.Projects), "folder") + " in " + standing.Base
	}
	if standing.Footprint != "" {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, strs.Full(standing.Footprint))
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
