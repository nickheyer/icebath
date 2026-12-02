package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	hooks *hooks.Hooks
}

func Register(host *status.Status, hk *hooks.Hooks) {
	host.Register(report{hooks: hk})
}

// The callbacks set on the agent's lifecycle hook points, in the full report: how many there are at each point, each by its name, and a
// warning at a point nothing in this icebath fires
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
		// Safe mode leaves every plugin and hook out, so what is set runs at no point
		row.Mark = status.Off
		row.Notes = append(row.Notes, "icebath runs in safe mode, so none of them runs.")
	}
	// Callbacks of each point, in the order the points were met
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
			item.Notes = []string{"Nothing in this icebath fires this point, so what is set on it never runs."}
		}
		for _, name := range at[point] {
			item.Rows = append(item.Rows, status.Row{Label: name})
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
