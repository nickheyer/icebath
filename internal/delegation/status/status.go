package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	delegation *delegation.Delegation
}

func Register(host *status.Status, dl *delegation.Delegation) {
	host.Register(report{delegation: dl})
}

// Where the subagents of delegate_task run, in the full report: the backend in use and whether it can run here, then every other one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Subagents run", Mark: status.Good}
	active, err := r.delegation.Active(cfg)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Nowhere", status.Bad, []string{strs.Full(err.Error())}
	} else {
		row.Value = active.Title
	}
	if model := cfg.GetString(delegationconfig.Model); model != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Model", Value: model})
	}
	for _, info := range r.delegation.List(cfg) {
		if err == nil && info.Name == active.Name {
			continue
		}
		other := status.Row{Label: info.Title, Value: "Can run here", Mark: status.Off}
		if !info.Available {
			other.Value = "Can't run here"
			if info.Reason != "" {
				other.Notes = []string{strs.Full(info.Reason)}
			}
		}
		row.Rows = append(row.Rows, other)
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
