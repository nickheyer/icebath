package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	manager *tools.Manager
}

func Register(registry *status.Registry, manager *tools.Manager) {
	registry.Register(report{manager: manager})
}

// The language servers that check the code the agent edits, in the full report: whether code is checked, the servers running now and
// where, those installed, and the folders kept out for not being trusted
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	read, err := r.manager.Report(ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{{Label: "Code checks", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	row := status.Row{Label: "Code checks", Value: "Off", Mark: status.Off}
	if read.Checking {
		installed := 0
		for _, server := range read.Servers {
			if server.Path != "" {
				installed++
			}
		}
		running := 0
		for _, client := range read.Clients {
			if client.Running {
				running++
			}
		}
		row = status.Row{Label: "Code checks", Value: strs.Count(installed, "language server") + " installed, " + strs.Number(float64(running)) +
			" running", Mark: status.Good}
		for _, client := range read.Clients {
			if client.Running {
				row.Rows = append(row.Rows, status.Row{Label: client.Server, Value: client.State + " in " + client.Root})
			}
		}
		if len(read.Skipped) > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Not trusted", Value: strs.And(read.Skipped), Mark: status.Warn,
				Notes: []string{"Code in these folders is not checked until they are trusted in /lsp."}})
		}
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
