package verify

import (
	"context"
	"strconv"
	"strings"

	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct{}

func registerStatus(registry *status.Registry) {
	registry.Register(report{})
}

// Sections reports verification reminder settings, trigger file types, and custom instructions.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Check before finishing", Value: "Never", Mark: status.Off}
	switch strings.ToLower(strings.TrimSpace(cfg.GetString(verifyconfig.OnStop))) {
	case verifyconfig.On:
		row.Value, row.Mark = "Always", status.Good
	case verifyconfig.Auto:
		row.Value, row.Mark = "Everywhere except chat apps", status.Good
	}
	if row.Mark == status.Off {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	checks, hooks := max(cfg.GetInt(verifyconfig.StopNudges), 0), max(cfg.GetInt(verifyconfig.MaxNudges), 0)
	row.Value += ", " + strs.Count(checks, "reminder") + " check reminders, then up to " + strconv.Itoa(hooks) + " hook reminders per reply"
	kinds := cfg.GetStringSlice(verifyconfig.Kinds)
	if len(kinds) == 0 {
		row.Mark = status.Warn
		row.Notes = []string{verifyconfig.Kinds + " is empty, so changes never trigger a check. Pick the file types that do in it."}
	}
	if ask.Depth != status.Brief {
		row.Rows = append(row.Rows, status.Row{Label: "Files to check", Value: strings.Join(kinds, ", ")})
		instructions := "Built-in default"
		if strings.TrimSpace(cfg.GetString(verifyconfig.Words)) != "" {
			instructions = "Custom (overridden by project .icebath/verify.md)"
		}
		row.Rows = append(row.Rows, status.Row{Label: "Instructions", Value: instructions})
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
