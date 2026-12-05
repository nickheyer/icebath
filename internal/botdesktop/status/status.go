package status

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	desktop *botdesktop.Desktop
}

func Register(host *status.Status, bd *botdesktop.Desktop) {
	host.Register(report{desktop: bd})
}

// The agent desktop of the profile, in the full report: where it runs, whether it is up and who holds it, what it lacks to start
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Agent desktop"}
	placed := r.desktop.Resolve(cfg)
	if placed.Where == botdesktop.Refused {
		row.Value, row.Mark, row.Notes = "Can't run with these settings", status.Off, []string{placed.Reason}
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	standing, err := r.desktop.Status(ctx, cfg)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Can't be read", status.Bad, []string{strs.Full(err.Error())}
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	where := "on this computer"
	if placed.Where == botdesktop.Terminal {
		where = "in the " + placed.Backend + " sandbox"
	}
	switch {
	case !standing.Supported:
		row.Value, row.Mark = "This computer can't run it", status.Off
	case !standing.Installed:
		row.Value, row.Mark = "Lacks "+strs.And(standing.Missing), status.Off
		if standing.Install != "" {
			row.Notes = append(row.Notes, "Install what it lacks with: "+standing.Install)
		}
	case standing.Running:
		row.Value, row.Mark = "Running "+where+", "+standing.Geometry, status.Good
	default:
		row.Value, row.Mark = "Stopped, runs "+where, status.Plain
		if standing.Blocker != "" {
			row.Mark = status.Warn
			row.Notes = append(row.Notes, strs.Full(standing.Blocker))
		}
	}
	if holder := r.desktop.Lease(cfg).Holder; holder != "" {
		held := map[string]string{botdesktop.Human: "You", botdesktop.Agent: "The agent"}[holder]
		row.Rows = append(row.Rows, status.Row{Label: "Held by", Value: strs.Filled(held, holder)})
	}
	if browser := strings.TrimSpace(standing.Browser); browser != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Its browser", Value: browser})
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}

// What the launcher of the agent desktop of the profile wrote, which outlives icebath, once a desktop started on this computer: the debug
// report carries the end of it and the logs keep it within its size
func (r report) Logs(cfg *config.Config) []status.Log {
	if path := filepath.Join(botdesktop.StateDir(cfg), botdesktop.LauncherLog); fsx.IsFile(path) {
		return []status.Log{{Title: "Agent desktop", Path: path}}
	}
	return nil
}
