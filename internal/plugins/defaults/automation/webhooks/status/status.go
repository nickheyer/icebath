package status

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	hooks *server.Service
}

func Register(registry *status.Registry, hooks *server.Service) {
	registry.Register(report{hooks: hooks})
}

// The webhooks of the profile: how many and whether the listener takes their events at every depth; where the listener is, whether the
// events of the profile are taken, and each webhook with its address and what it does in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	hooks, addresses, err := r.hooks.Hooks(cfg)
	if err != nil {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Webhooks", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	if len(hooks) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Webhooks", Value: "None", Mark: status.Off}}}}
	}
	listener := r.hooks.Listener(cfg)
	row := status.Row{Label: "Webhooks", Value: strs.Count(len(hooks), "webhook"), Mark: status.Good}
	switch {
	case !listener.GetEnabled():
		row.Value, row.Mark = row.Value+", the listener is turned off", status.Warn
	case !listener.GetListening():
		row.Value, row.Mark = row.Value+", nothing listens", status.Bad
		if problem := listener.GetProblem(); problem != "" {
			row.Notes = append(row.Notes, strs.Full(problem))
		}
	case !listener.GetServed():
		row.Value, row.Mark = row.Value+", no icebath takes the events of "+cfg.Profile(), status.Warn
	default:
		row.Value += ", listening at " + listener.GetAddress()
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	if listener.GetListening() && !listener.GetHere() {
		row.Notes = append(row.Notes, "Another icebath of this computer holds the listener and hands this one the events of its profiles.")
	}
	for i, hook := range hooks {
		item := status.Row{Label: hook.Name, Value: addresses[i], Mark: status.Good}
		if hook.Disabled {
			item.Mark = status.Off
			item.Value += ", turned off"
		}
		if hook.Declared {
			declared := status.Row{Label: "Declared", Value: "In the settings at " + hook.Setting}
			if hook.Managed != "" {
				declared.Value = "By your administrator, at " + hook.Setting
			}
			if hook.Problem != "" {
				item.Mark, declared.Mark = status.Bad, status.Bad
				declared.Notes = append(declared.Notes, "It takes no event until it reads. "+hook.Problem)
			}
			item.Rows = append(item.Rows, declared)
		}
		does := "Runs the agent"
		switch {
		case hook.CronJob != "":
			does = "Runs the scheduled job " + hook.CronJob
		case hook.DeliverOnly:
			does = "Delivers the event as it is"
		}
		if hook.Deliver != "" {
			does += ", delivered to " + hook.Deliver
		}
		item.Rows = append(item.Rows, status.Row{Label: "Does", Value: does})
		if len(hook.Resources) > 0 {
			item.Rows = append(item.Rows, status.Row{Label: "Subscribes to", Value: strings.Join(hook.Resources, ", ")})
		}
		switch scheme, _ := hooksig.Named(hook.Scheme); {
		case hook.Unsigned:
			item.Rows = append(item.Rows, status.Row{Label: "Signature", Value: "None asked", Mark: status.Warn})
		case hook.Kind == "":
			signature := status.Row{Label: "Signature", Value: scheme.Title}
			if scheme.Replayable {
				signature.Mark = status.Warn
				signature.Notes = append(signature.Notes, "It carries no time, so whoever saw an event can send it again.")
			}
			if hook.Previous != "" && time.Now().Before(hook.PreviousUntil) {
				signature.Notes = append(signature.Notes, "The secret before its last rotation is taken too until "+
					hook.PreviousUntil.Local().Format("Jan 2 15:04")+".")
			}
			item.Rows = append(item.Rows, signature)
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
