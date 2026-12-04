package status

import (
	"context"
	"strings"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agenttools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The hints of the folders the agent's work first enters
type hinting struct {
	hints *agenttools.Hints
}

// Whether the agent is given the instruction files of the folders its tools first enter, and how many it was given since icebath
// started. In the full report the files the newest were of
func (h hinting) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Folder hints", Value: "Off", Mark: status.Off}
	switch {
	case cfg.GetBool(agentconfig.IgnoreRules):
		row.Value = "Off, as project rules are skipped"
	case cfg.GetBool(agentconfig.SubdirectoryHints):
		given := h.hints.Given()
		row.Value, row.Mark = "On, "+strs.Count(given.Hints, "hint")+" given since icebath started", status.Good
		var held []string
		if given.Blocked > 0 {
			held = append(held, strs.Count(given.Blocked, "file")+" held back as it looked like instructions slipped in")
		}
		if given.Cut > 0 {
			held = append(held, strs.Count(given.Cut, "file")+" cut to what a hint keeps")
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
