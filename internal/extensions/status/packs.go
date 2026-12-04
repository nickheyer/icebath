package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type packs struct {
	extensions *extensions.Extensions
}

// The packs the profile installed extensions with, in the full report: each with where it came from, when, what it names and what it lacks
func (p packs) Sections(_ context.Context, ask status.Ask) []status.Section {
	records := p.extensions.Packs(ask.Config)
	if ask.Depth == status.Brief || len(records) == 0 {
		return nil
	}
	row := status.Row{Label: "Packs", Value: strs.Count(len(records), "pack") + " installed"}
	for _, record := range records {
		item := status.Row{Label: record.Name, Value: "From " + record.Source + ", " + record.Installed.Local().Format(time.DateOnly)}
		if record.Version != "" {
			item.Value = record.Version + ", from " + record.Source + ", " + record.Installed.Local().Format(time.DateOnly)
		}
		item.Rows = append(item.Rows, status.Row{Label: "Names", Value: strs.Count(len(record.Parts), "extension")})
		if len(record.Brought)+len(record.Skills) > 0 {
			item.Rows = append(item.Rows, status.Row{Label: "Brought", Value: strs.And(append(append([]string{}, record.Brought...),
				record.Skills...))})
		}
		if gaps := p.extensions.PackGaps(ask.Config, record); len(gaps) > 0 {
			item.Mark = status.Warn
			for _, gap := range gaps {
				item.Notes = append(item.Notes, strs.Full(gap))
			}
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
