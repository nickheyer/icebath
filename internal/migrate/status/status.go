package status

import (
	"context"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	migrate *migrate.Migrate
}

func Register(host *status.Status, mg *migrate.Migrate) {
	host.Register(report{migrate: mg})
}

// Status section metadata for imported setups.
const (
	section = "migrate"
	title   = "Imported setups"
	order   = 105
)

// Sections reports imported external agent setups, their item counts, and upstream status in deep checks.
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
			row.Value, row.Mark = "Undone "+ago(last.Undone)+" (from "+from+")", status.Off
		case migrate.Running:
			row.Value, row.Mark = "Interrupted "+ago(last.At)+" (from "+from+")", status.Warn
			row.Notes = []string{"Run /migrate again " + last.Source + " to import remaining items."}
		default:
			row.Value = "Imported " + ago(last.At) + " from " + from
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
				row.Notes = append(row.Notes, "Source changed upstream; run /migrate again "+last.Source+" to sync.")
			}
		}
		rows = append(rows, row)
	}
	for _, aside := range record.Cleaned {
		rows = append(rows, status.Row{Label: "Renamed source", Value: filepath.Clean(aside.From) + " renamed to " + filepath.Clean(aside.To) +
			" (" + ago(aside.At) + ")"})
	}
	return []status.Section{{Name: section, Title: title, Order: order, Rows: rows}}
}

// Formats the elapsed time since at as a relative string.
func ago(at time.Time) string {
	return strs.About(time.Since(at)) + " ago"
}
