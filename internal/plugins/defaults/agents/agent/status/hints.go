package status

import (
	"context"
	"strings"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agenttools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// hinting reports folder-hint configuration and counts for status output.
type hinting struct {
	hints *agenttools.Hints
}

// Sections reports whether subdirectory instruction hints are enabled, how many were injected since startup, and recent files in full reports.
func (h hinting) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Folder hints", Value: "Off", Mark: status.Off}
	switch {
	case cfg.GetBool(agentconfig.IgnoreRules):
		row.Value = "Off because project rules are skipped"
	case cfg.GetBool(agentconfig.SubdirectoryHints):
		given := h.hints.Given()
		row.Value, row.Mark = "On, "+strs.Count(given.Hints, "hint")+" injected since startup", status.Good
		var held []string
		if given.Blocked > 0 {
			held = append(held, strs.Count(given.Blocked, "file")+" blocked as suspected prompt injection")
		}
		if given.Cut > 0 {
			held = append(held, strs.Count(given.Cut, "file")+" truncated to the hint size limit")
		}
		if len(held) > 0 {
			row.Value += ", " + strings.Join(held, ", ")
		}
		if ask.Depth != status.Brief {
			for _, path := range given.Recent {
				row.Rows = append(row.Rows, status.Row{Label: "Hinted", Value: fsx.Tilde(path)})
			}
		}
	}
	return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
}
