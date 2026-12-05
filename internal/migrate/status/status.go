package status

import (
	"context"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	migrate *migrate.Migrate
}

func Register(host *status.Status, mg *migrate.Migrate) {
	host.Register(report{migrate: mg})
}

// Section of the setups brought in, beside the extensions
const (
	section = "migrate"
	title   = "Imported setups"
	order   = 105
)

// Sections returns the setups the profile imported from other agent programs: each with its source and time at every depth, its outcome
// in the full report, and whether its source changed since in the deep report, which reads every source again.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	record, err := migrate.Read(ask.Config)
	if err != nil {
		return []status.Section{{Name: section, Title: title, Order: order, Rows: []status.Row{{Label: "Record", Value: "Could not load",
			Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}}}}
	}
	places := record.Places()
	if len(places) == 0 {
		return nil
	}
	moved := map[string]migrate.Standing{}
	if ask.Depth == status.Deep {
		if standings, err := r.migrate.Standings(ctx, ask.Config); err == nil {
			for _, standing := range standings {
				moved[standing.Import.ID] = standing
			}
		}
	}
	var rows []status.Row
	for _, each := range places {
		last, ok := record.Last(each.Source, each.Place)
		if !ok {
			last = each
		}
		row := status.Row{Label: last.Title, Mark: status.Good}
		from := "a pasted export"
		if last.Place != "" {
			from = filepath.Clean(last.Place)
		}
		switch last.State {
		case migrate.Undone:
			row.Value, row.Mark = "Taken back "+ago(last.Undone)+", from "+from, status.Off
		case migrate.Running:
			row.Value, row.Mark = "Cut short "+ago(last.At)+", from "+from, status.Warn
			row.Notes = []string{"/migrate again " + last.Source + " brings in the rest."}
		default:
			row.Value = "Brought in " + ago(last.At) + " from " + from
		}
		if ask.Depth != status.Brief {
			landed, left, failed := 0, 0, 0
			for _, held := range last.Things {
				switch {
				case held.Landed != nil:
					landed++
				case held.Failed != "":
					failed++
				case held.Left:
					left++
				}
			}
			row.Rows = append(row.Rows, status.Row{Label: "Imported", Value: strs.Count(landed, "item")},
				status.Row{Label: "Skipped", Value: strs.Count(left, "item")})
			if failed > 0 {
				row.Rows = append(row.Rows, status.Row{Label: "Failed", Value: strs.Count(failed, "item"), Mark: status.Warn})
			}
			if last.Keys {
				row.Rows = append(row.Rows, status.Row{Label: "Keys", Value: "Imported into the profile's .env"})
			}
			if last.Snapshot != "" {
				row.Rows = append(row.Rows, status.Row{Label: "Backup snapshot", Value: last.Snapshot})
			}
		}
		if standing, ok := moved[last.ID]; ok {
			switch {
			case standing.Gone != "":
				row.Notes = append(row.Notes, strs.Full(standing.Gone))
			case standing.Moved():
				row.Mark = status.Warn
				row.Notes = append(row.Notes, "It changed since: /migrate again "+last.Source+" brings in what changed.")
			}
		}
		rows = append(rows, row)
	}
	for _, aside := range record.Cleaned {
		rows = append(rows, status.Row{Label: "Renamed source", Value: filepath.Clean(aside.From) + " renamed to " + filepath.Clean(aside.To) + ", " +
			ago(aside.At)})
	}
	return []status.Section{{Name: section, Title: title, Order: order, Rows: rows}}
}

// How long ago, in words
func ago(at time.Time) string {
	return strs.About(time.Since(at)) + " ago"
}
