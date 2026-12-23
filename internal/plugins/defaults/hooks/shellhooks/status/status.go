package status

import (
	"context"
	"strconv"
	"strings"
	"time"

	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	shell *hooks.Registrant
}

func Register(registry *status.Registry, shell *hooks.Registrant) {
	registry.Register(report{shell: shell})
}

// Sections reports status summaries for configured shell hooks, and summaries and per-folder details for configured hook folders.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	var rows []status.Row
	if row, ok := r.hooks(ask); ok {
		rows = append(rows, row)
	}
	if row, ok := r.folders(ask); ok {
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return []status.Section{{Name: status.Extensions, Rows: rows}}
}

// hooks summarizes the shell hooks of the profile: how many run, wait for approval, and keep failing.
func (r report) hooks(ask status.Ask) (status.Row, bool) {
	cfg := ask.Config
	views, _, err := r.shell.Overview(cfg)
	if err != nil {
		return status.Row{Label: "Shell hooks", Value: "Can't be read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}, true
	}
	if len(views) == 0 {
		return status.Row{}, false
	}
	accept := cfg.GetBool(shellconfig.AutoAccept)
	runs := r.shell.Runs(cfg)
	running, waiting, failing := 0, 0, 0
	for _, view := range views {
		switch {
		case view.Pending(accept):
			waiting++
		default:
			running++
			if ran, ok := runs[hooks.HookKey(view.Spec)]; ok && hooks.Failing(ran) {
				failing++
			}
		}
	}
	parts := []string{strs.Count(len(views), "hook"), strconv.Itoa(running) + " running"}
	row := status.Row{Label: "Shell hooks", Mark: status.Good}
	if waiting > 0 {
		parts = append(parts, strconv.Itoa(waiting)+" pending approval")
		row.Notes = append(row.Notes, "Approve a hook with "+hooks.Slash("allow", "<event>", "<command>")+", or every one with "+
			hooks.Slash("accept")+".")
	}
	if failing > 0 {
		parts = append(parts, strconv.Itoa(failing)+" failing")
		row.Notes = append(row.Notes, "See why with "+hooks.Slash("check")+".")
	}
	if accept {
		parts = append(parts, "automatic approval on")
	}
	row.Value = strings.Join(parts, ", ")
	if waiting+failing > 0 {
		row.Mark = status.Warn
	}
	return row, true
}

// folders summarizes the hook folders of the profile, with a row for each one beyond a brief report.
func (r report) folders(ask status.Ask) (status.Row, bool) {
	cfg := ask.Config
	if !cfg.GetBool(shellconfig.Folders) {
		if ask.Depth == status.Brief {
			return status.Row{}, false
		}
		return status.Row{Label: "Hook folders", Value: "Turned off", Mark: status.Off}, true
	}
	found := r.shell.Folders(cfg)
	if len(found) == 0 {
		if ask.Depth == status.Brief {
			return status.Row{}, false
		}
		return status.Row{Label: "Hook folders", Value: strs.Count(0, "folder"), Mark: status.Off,
			Notes: []string{"Place a folder containing HOOK.yaml in " + strings.Join(hooks.Roots(cfg), " or ") + " and approve it to run."}}, true
	}
	runs := r.shell.Runs(cfg)
	running, waiting, broken, failing, unfired := 0, 0, 0, 0, 0
	row := status.Row{Label: "Hook folders"}
	for _, f := range found {
		ran, ok := runs[hooks.FolderKey(f.Dir)]
		// Events declared by this folder that no registered component emits.
		idle := r.shell.Idle(f)
		if f.Err == nil && !f.Off && len(idle) > 0 {
			unfired++
		}
		switch {
		case f.Err != nil:
			broken++
		case f.Off:
		case f.Pending():
			waiting++
		default:
			running++
			if ok && hooks.Failing(ran) {
				failing++
			}
		}
		if ask.Depth == status.Brief {
			continue
		}
		item := status.Row{Label: f.Folder.Name, Value: f.State(), Mark: mark(f, ran, ok)}
		if f.Err != nil {
			item.Label, item.Notes = f.Base, []string{f.Err.Error()}
		}
		if f.Pending() {
			item.Notes = append(item.Notes, "Approve it with "+hooks.Slash("folder", f.Base, "allow")+".")
		}
		where := f.Dir
		if f.From == hooks.FromShared {
			where += " (shared across profiles)"
		}
		item.Rows = append(item.Rows, status.Row{Label: "Folder", Value: where})
		if f.Err == nil {
			var events []string
			for _, event := range f.Folder.Events {
				events = append(events, event.Name)
			}
			named := status.Row{Label: "Events", Value: strings.Join(events, ", ")}
			if len(idle) > 0 {
				named.Mark = status.Warn
				named.Notes = []string{"No component emits " + strs.And(idle) + ", so this hook folder will not trigger."}
			}
			item.Rows = append(item.Rows, named, status.Row{Label: "Command", Value: f.Folder.Command})
		}
		if ok {
			last := status.Row{Label: "Last run", Value: ran.At.Local().Format(time.DateTime) + ", " + words(ran.Outcome)}
			if !ran.FailedAt.IsZero() {
				last.Notes = append(last.Notes, "Last failed "+ran.FailedAt.Local().Format(time.DateTime)+": "+strs.Full(ran.Failure))
			}
			item.Rows = append(item.Rows, last)
		}
		row.Rows = append(row.Rows, item)
	}
	parts := []string{strs.Count(len(found), "folder"), strconv.Itoa(running) + " running"}
	if waiting > 0 {
		parts = append(parts, strconv.Itoa(waiting)+" pending approval")
	}
	if broken > 0 {
		parts = append(parts, strconv.Itoa(broken)+" unreadable")
	}
	if failing > 0 {
		parts = append(parts, strconv.Itoa(failing)+" failing")
	}
	if unfired > 0 {
		parts = append(parts, strconv.Itoa(unfired)+" with unfired events")
	}
	row.Value = strings.Join(parts, ", ")
	row.Mark = status.Good
	if waiting+broken+failing+unfired > 0 {
		row.Mark = status.Warn
	}
	return row, true
}

// mark maps folder state and recent failures to a status indicator.
func mark(f hooks.Folder, ran hooks.Ran, ok bool) status.Mark {
	switch {
	case f.Err != nil, ok && hooks.Failing(ran):
		return status.Bad
	case f.Off:
		return status.Off
	case f.Pending():
		return status.Warn
	}
	return status.Good
}

// words returns a short label describing a hook run outcome.
func words(outcome string) string {
	switch outcome {
	case hooks.RanLate:
		return "timed out"
	case hooks.RanFailed:
		return "failed"
	}
	return "succeeded"
}
