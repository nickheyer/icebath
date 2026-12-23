package status

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	hooks *server.Service
}

func Register(registry *status.Registry, hooks *server.Service) status.Registrant {
	told := report{hooks: hooks}
	registry.Register(told)
	return told
}

// Sections reports webhook listener health and per-webhook configuration for the profile.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	hooks, addresses, err := r.hooks.Hooks(cfg)
	if err != nil {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Webhooks", Value: "Cannot be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	if len(hooks) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Automation, Rows: []status.Row{{Label: "Webhooks", Mark: status.Off}}}}
	}
	listener := r.hooks.Listener(cfg)
	row := status.Row{Label: "Webhooks", Value: strs.Count(len(hooks), "webhook"), Mark: status.Good}
	switch {
	case !listener.GetEnabled():
		row.Value, row.Mark = row.Value+", listener disabled", status.Warn
	case !listener.GetListening():
		row.Value, row.Mark = row.Value+", not listening", status.Bad
		if problem := listener.GetProblem(); problem != "" {
			row.Notes = append(row.Notes, strs.Full(problem))
		}
	case !listener.GetServed():
		row.Value, row.Mark = row.Value+", events for "+cfg.Profile()+" are not accepted", status.Warn
	default:
		row.Value += ", listening at " + listener.GetAddress()
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
	}
	if listener.GetListening() && !listener.GetHere() {
		row.Notes = append(row.Notes, "Another icebath process runs the listener and forwards events for this instance's profiles.")
	}
	for i, hook := range hooks {
		item := status.Row{Label: hook.Name, Value: addresses[i], Mark: status.Good}
		if hook.Disabled {
			item.Mark = status.Off
			item.Value += ", disabled"
		}
		if hook.Declared {
			declared := status.Row{Label: "Declared", Value: "In settings at " + hook.Setting}
			if hook.Managed != "" {
				declared.Value = "By administrator at " + hook.Setting
			}
			if hook.Problem != "" {
				item.Mark, declared.Mark = status.Bad, status.Bad
				declared.Notes = append(declared.Notes, "Events are rejected until this route is valid. "+hook.Problem)
			}
			item.Rows = append(item.Rows, declared)
		}
		does := "Runs the agent"
		switch {
		case hook.CronJob != "":
			does = "Fires a scheduled job"
		case hook.DeliverOnly:
			does = "Delivers the message without the agent"
		}
		item.Rows = append(item.Rows, status.Row{Label: "Does", Value: does}, status.Row{Label: "Delivers to", Value: r.hooks.Shown(ctx, cfg, hook)})
		if len(hook.Resources) > 0 {
			item.Rows = append(item.Rows, status.Row{Label: "Subscribes to", Value: strings.Join(hook.Resources, ", ")})
		}
		switch scheme, _ := hooksig.Named(hook.Scheme); {
		case hook.Unsigned:
			item.Rows = append(item.Rows, status.Row{Label: "Signature", Value: "None required", Mark: status.Warn})
		case hook.Kind == "":
			signature := status.Row{Label: "Signature", Value: scheme.Title}
			if scheme.Replayable {
				signature.Mark = status.Warn
				signature.Notes = append(signature.Notes, "It signs no timestamp, so a captured event can be replayed.")
			}
			if hook.Previous != "" && time.Now().Before(hook.PreviousUntil) {
				signature.Notes = append(signature.Notes, "Previous secret remains accepted until "+
					hook.PreviousUntil.Local().Format("Jan 2 15:04")+".")
			}
			item.Rows = append(item.Rows, signature)
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Automation, Rows: []status.Row{row}}}
}
