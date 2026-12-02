package status

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	batches *server.Batches
}

func Register(registry *status.Registry, batches *server.Batches) {
	registry.Register(report{batches: batches})
}

// The batches of the profile: how many and how many go on at every depth, each with how far it got and what it took in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	records := r.batches.Records(ask.Config)
	if len(records) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Batches", Value: "None", Mark: status.Off}}}}
	}
	going := 0
	for _, record := range records {
		if record.State == server.Running {
			going++
		}
	}
	row := status.Row{Label: "Batches", Value: strs.Count(len(records), "batch"), Mark: status.Good}
	if going > 0 {
		row.Value += fmt.Sprintf(", %d going on", going)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	for _, record := range records {
		item := status.Row{Label: record.Name, Value: fmt.Sprintf("%s, %d of %d rows done", record.State, record.Done+record.Skipped,
			record.Total), Mark: status.Good}
		switch record.State {
		case server.Running:
			item.Mark = status.Plain
		case server.Cut, server.Failed:
			item.Mark = status.Warn
			item.Notes = append(item.Notes, strs.Full(record.Reason))
		case server.Stopped:
			item.Mark = status.Off
		}
		u := record.Usage
		item.Rows = append(item.Rows, status.Row{Label: "Rows", Value: fmt.Sprintf("%d discarded, %d failed", record.Discarded, record.Failed)},
			status.Row{Label: "Tokens", Value: fmt.Sprintf("%s in, %s out, %s", strs.Thousands(u.Input), strs.Thousands(u.Output),
				strs.Count(int(u.Calls), "model call"))},
			status.Row{Label: "Folder", Value: record.Folder})
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
