package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	hooks *hooks.Hooks
}

func Register(host *status.Status, hk *hooks.Hooks) {
	host.Register(report{hooks: hk})
}

// Sections reports registered hook callbacks per point for the full status report, warning on points nothing fires.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	set := r.hooks.Hooks(ask.Config)
	row := status.Row{Label: "Hooks", Value: strs.Count(len(set), "callback") + " set", Mark: status.Plain}
	switch {
	case len(set) == 0:
		row.Value, row.Mark = "None set", status.Off
	case ask.Config.GetBool(launchconfig.SafeMode):
		// Safe mode disables all plugins and hooks.
		row.Mark = status.Off
		row.Notes = append(row.Notes, "Safe mode is active, so no hooks run.")
	}
	// Group callbacks by hook point in encounter order.
	var points []string
	at := map[string][]string{}
	for _, hook := range set {
		if len(at[hook.Point]) == 0 {
			points = append(points, hook.Point)
		}
		at[hook.Point] = append(at[hook.Point], strs.Filled(hook.Name, hook.Owner))
	}
	for _, point := range points {
		item := status.Row{Label: point, Value: strs.Count(len(at[point]), "callback")}
		if len(r.hooks.Fired(point)) == 0 {
			item.Mark, row.Mark = status.Warn, status.Warn
			item.Notes = []string{"No component fires this hook point, so these callbacks never run."}
		}
		for _, name := range at[point] {
			item.Rows = append(item.Rows, status.Row{Label: name})
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
