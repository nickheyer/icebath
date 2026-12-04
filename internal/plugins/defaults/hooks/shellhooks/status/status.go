package status

import (
	"context"
	"strconv"
	"strings"
	"time"

	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	shell *hooks.Registrant
}

func Register(registry *status.Registry, shell *hooks.Registrant) {
	registry.Register(report{shell: shell})
}

// The hook folders of the profile: how many there are, how many run and how many wait to be allowed, can't be read, keep failing or name
// events nothing in this icebath fires, at every depth while there are any. Each folder with where it is, its events, how it stands and
// its last run in the full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	if !cfg.GetBool(shellconfig.Folders) {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "Hook folders", Value: "Turned off", Mark: status.Off}}}}
	}
	found := r.shell.Folders(cfg)
	if len(found) == 0 {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{{Label: "Hook folders", Value: strs.Count(0, "folder"), Mark: status.Off,
			Notes: []string{"A folder with a HOOK.yaml dropped in " + strings.Join(hooks.Roots(cfg), " or ") + " runs once you allow it."}}}}}
	}
	runs := r.shell.Runs(cfg)
	running, waiting, broken, failing, unfired := 0, 0, 0, 0, 0
	row := status.Row{Label: "Hook folders"}
	for _, f := range found {
		ran, ok := runs[hooks.FolderKey(f.Dir)]
		// Events of the folder nothing in this icebath fires, on which it never runs
		idle := r.shell.Idle(f)
		if f.Err == nil && !f.Off && len(idle) > 0 {
			unfired++
		}
		switch {
		case f.Err != nil:
			broken++
		case f.Off:
		case !f.Runs():
			waiting++
		default:
			running++
			if ok && ran.Failures >= hooks.Late {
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
		where := f.Dir
		if f.From == hooks.FromShared {
			where += ", shared by every profile"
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
				named.Notes = []string{"Nothing in this icebath fires " + strs.And(idle) + ", so it never runs on " + them(len(idle)) + "."}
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
		parts = append(parts, strconv.Itoa(waiting)+" waiting to be allowed")
	}
	if broken > 0 {
		parts = append(parts, strconv.Itoa(broken)+" that can't be read")
	}
	if failing > 0 {
		parts = append(parts, strconv.Itoa(failing)+" failing")
	}
	if unfired > 0 {
		parts = append(parts, strconv.Itoa(unfired)+" naming events nothing fires")
	}
	row.Value = strings.Join(parts, ", ")
	row.Mark = status.Good
	if waiting+broken+failing+unfired > 0 {
		row.Mark = status.Warn
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}

// It for one thing and them for several
func them(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// How a folder stands as a mark: bad while it can't be read or keeps failing, a warning while it waits to be allowed, off while turned off
func mark(f hooks.Folder, ran hooks.Ran, ok bool) status.Mark {
	switch {
	case f.Err != nil, ok && ran.Failures >= hooks.Late:
		return status.Bad
	case f.Off:
		return status.Off
	case !f.Runs():
		return status.Warn
	}
	return status.Good
}

// How a run ended, in words
func words(outcome string) string {
	switch outcome {
	case hooks.RanLate:
		return "ran out of time"
	case hooks.RanFailed:
		return "failed"
	}
	return "went well"
}
