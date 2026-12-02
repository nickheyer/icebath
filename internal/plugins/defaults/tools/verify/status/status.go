package status

import (
	"context"
	"strconv"
	"strings"

	verifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct{}

func Register(registry *status.Registry) {
	registry.Register(report{})
}

// When the agent is sent back to check its work before it finishes a reply: never, always or everywhere but in chat apps, how often, which
// changed files ask for it and whose words it is told
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Check before finishing", Value: "Never", Mark: status.Off}
	switch strings.ToLower(strings.TrimSpace(cfg.GetString(verifyconfig.OnStop))) {
	case verifyconfig.On:
		row.Value, row.Mark = "Always", status.Good
	case verifyconfig.Auto:
		row.Value, row.Mark = "Everywhere but in chat apps", status.Good
	}
	if row.Mark == status.Off {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	checks, hooks := max(cfg.GetInt(verifyconfig.StopNudges), 0), max(cfg.GetInt(verifyconfig.MaxNudges), 0)
	row.Value += ", " + strs.Count(checks, "reminder") + " to check, then up to " + strconv.Itoa(hooks) + " from hooks, in one reply"
	kinds := cfg.GetStringSlice(verifyconfig.Kinds)
	if len(kinds) == 0 {
		row.Mark = status.Warn
		row.Notes = []string{"Files to check names no kind of file, so no change ever asks for a check. Pick some in /settings verify."}
	}
	if ask.Depth != status.Brief {
		row.Rows = append(row.Rows, status.Row{Label: "Files to check", Value: strings.Join(kinds, ", ")})
		words := "The built-in words"
		if strings.TrimSpace(cfg.GetString(verifyconfig.Words)) != "" {
			words = "Your own, a project's .icebath/verify.md over them"
		}
		row.Rows = append(row.Rows, status.Row{Label: "Words", Value: words})
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
