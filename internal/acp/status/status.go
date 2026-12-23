package status

import (
	"context"

	acpconfig "github.com/lotekrelay/icebath/v2/internal/acp/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// Sections reports whether ACP editor connections and edit approvals are enabled for the profile.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Code editors", Value: "Disabled", Mark: status.Off}
	if cfg.GetBool(acpconfig.Enabled) {
		row = status.Row{Label: "Code editors", Value: "Available over the Agent Client Protocol while the server runs", Mark: status.Good}
		if edits := status.Chosen(cfg, acpconfig.Edits); edits != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Edits", Value: edits})
		}
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
