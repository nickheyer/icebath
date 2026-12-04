package status

import (
	"context"
	"time"

	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	curator *server.Curator
}

func Register(registry *status.Registry, curator *server.Curator) {
	registry.Register(report{curator: curator})
}

// The curator that tidies the skills of the profile, in the full report: whether it runs now, is paused, and when it last ran. And the
// snapshots of the skills it keeps
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	paused, running, last, runs, _ := r.curator.State(ask.Config)
	row := status.Row{Label: "Skill curator", Value: "Never ran"}
	switch {
	case running:
		row.Value, row.Mark = "Running now", status.Good
	case paused:
		row.Value, row.Mark = "Paused", status.Off
	case !last.IsZero():
		row.Value = "Last ran " + last.Local().Format(time.DateTime)
	}
	if runs > 0 {
		row.Value += ", " + strs.Count(runs, "run") + " in all"
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row, r.snapshots(ask)}}}
}

// How many snapshots of the skills are kept and the newest, or why there are none
func (r report) snapshots(ask status.Ask) status.Row {
	row := status.Row{Label: "Skill snapshots"}
	snaps, err := r.curator.Snapshots(ask.Config)
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be read", status.Warn, []string{strs.Full(err.Error())}
	case len(snaps) > 0:
		row.Value = strs.Count(len(snaps), "snapshot") + ", the newest " + snaps[0].Created.Local().Format(time.DateTime)
	case ask.Config.GetBool(curatorconfig.BackupEnabled):
		row.Value = "None yet"
	default:
		row.Value, row.Mark = "Off", status.Off
	}
	return row
}
