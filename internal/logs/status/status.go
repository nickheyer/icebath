package status

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// lately limits unexpected exit reporting to the past week.
const lately = 7 * 24 * time.Hour

type report struct {
	logs *logs.Logs
}

func Register(host *status.Status, lg *logs.Logs) {
	host.Register(report{logs: lg})
}

// Named returns a callback listing feature-owned logs for status and rotation.
func Named(host *status.Status) func(cfg *config.Config) []logs.Named {
	return func(cfg *config.Config) []logs.Named {
		var out []logs.Named
		for _, file := range host.Logs(cfg) {
			out = append(out, logs.Named{Title: file.Title, Path: file.Path, Held: file.Held})
		}
		return out
	}
}

// Sections builds the Logs status section, reporting active write failures, unexpected exits from the past week, and log configuration and
// sizes.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var rows []status.Row
	for at, failure := range r.logs.Failing() {
		rows = append(rows, status.Row{Label: filepath.Base(at), Value: "Writes failing since " + failure.Since.Local().Format(time.DateTime),
			Mark: status.Bad, Notes: []string{strs.Sentence(failure.Err.Error()), "Log entries are lost while writes fail. Use /doctor logs to diagnose the problem."}})
	}
	var ended, stopped []logs.Exit
	for _, exit := range r.logs.Exits() {
		switch {
		case time.Since(exit.Found) >= lately:
		case exit.Reason != "":
			stopped = append(stopped, exit)
		default:
			ended = append(ended, exit)
		}
	}
	if len(ended) > 0 {
		row := status.Row{Label: "Unexpected exits", Value: strs.Count(len(ended), "process") + " in the last week", Mark: status.Warn,
			Notes: []string{"Processes were killed, crashed or interrupted by host shutdown. Check the icebath log for their last activity."}}
		for _, exit := range ended {
			said := "started " + exit.Started.Local().Format(time.DateTime) + ", found gone " + exit.Found.Local().Format(time.DateTime)
			if exit.Crashed {
				said += " (crash details in crash.log)"
			}
			gone := status.Row{Label: "icebath " + exit.Kind() + " " + exit.Version, Value: said}
			if exit.Memory != nil {
				gone.Notes = append(gone.Notes, exit.Memory.Words()+".")
			}
			row.Rows = append(row.Rows, gone)
		}
		rows = append(rows, row)
	}
	if len(stopped) > 0 {
		row := status.Row{Label: "Recorded exits", Value: strs.Count(len(stopped), "process") + " in the last week",
			Mark: status.Warn, Notes: []string{"Each process recorded why it exited, shown below with where to look next."}}
		for _, exit := range stopped {
			said := "started " + exit.Started.Local().Format(time.DateTime) + ", exited " +
				cmp.Or(exit.Exited, exit.Found).Local().Format(time.DateTime)
			notes := []string{exit.Why() + "."}
			if exit.Class == logs.ExitMemoryStarved {
				notes = append(notes, "Host memory was critical when it ended, so it was starved of memory rather than stuck.")
			}
			row.Rows = append(row.Rows, status.Row{Label: "icebath " + exit.Kind() + " " + exit.Version, Value: said, Notes: notes})
		}
		rows = append(rows, row)
	}
	if ask.Depth == status.Brief {
		if len(rows) == 0 {
			return nil
		}
		return []status.Section{{Name: status.Logs, Rows: rows}}
	}
	files := status.Row{Label: "Log files", Value: r.logs.FolderOf(cfg.Profile()), Rows: []status.Row{
		{Label: "Shared logs", Value: r.logs.Folder()},
		{Label: "Log level", Value: status.Chosen(cfg, logsconfig.Level)},
		{Label: "Terminal output", Value: r.terminal(cfg)},
		{Label: "Rotation", Value: strs.Size(float64(cfg.GetInt(logsconfig.MaxSize))) + ", " +
			strs.Count(cfg.GetInt(logsconfig.Backups), "older file") + " kept"},
		{Label: "Component logs", Value: apart(cfg)},
		{Label: "Remote access", Value: status.Chosen(cfg, logsconfig.Chats)},
	}}
	for _, file := range r.logs.Catalog(cfg) {
		if !file.Own && file.Name != "crash" {
			continue
		}
		row := status.Row{Label: file.Title, Value: "No log yet", Mark: status.Off}
		if !file.Written.IsZero() {
			row = status.Row{Label: file.Title, Value: strs.Size(float64(file.Size)) + ", written " + file.Written.Local().Format(time.DateTime)}
			if file.Older > 0 {
				row.Value += ", " + strs.Count(file.Older, "older file")
			}
		}
		if file.Name == "crash" && (file.Size > 0 || file.Older > 0) && !file.Written.IsZero() && time.Since(file.Written) < lately {
			row.Mark = status.Warn
			row.Notes = []string{"An icebath process crashed in the last week. /logs crash shows its last output."}
		}
		files.Rows = append(files.Rows, row)
	}
	return []status.Section{{Name: status.Logs, Rows: append([]status.Row{files}, rows...)}}
}

// terminal formats the Terminal output setting, including the effective level for Auto.
func (r report) terminal(cfg *config.Config) string {
	said := status.Chosen(cfg, logsconfig.Terminal)
	if cfg.GetString(logsconfig.Terminal) != logsconfig.Auto {
		return said
	}
	switch some, all := r.logs.Shown(cfg); {
	case all:
		return said + " (full log)"
	case some:
		return said + " (warnings and errors)"
	}
	return said + " (disabled)"
}

// apart joins configured component log names into a comma-separated list.
func apart(cfg *config.Config) string {
	parts := slices.Sorted(slices.Values(cfg.GetStringSlice(logsconfig.Apart)))
	return strings.Join(parts, ", ")
}

// Logs returns the log files included in a debug report.
func (r report) Logs(cfg *config.Config) []status.Log {
	mine, own := r.logs.FolderOf(cfg.Profile()), r.logs.Folder()
	out := []status.Log{
		{Title: "icebath", Path: filepath.Join(mine, logs.Main), Whole: true},
		{Title: "Warnings and errors", Path: filepath.Join(mine, logs.Errors), Lines: 100},
	}
	if own != mine {
		out = append(out, status.Log{Title: "icebath (shared)", Path: filepath.Join(own, logs.Main), Whole: true},
			status.Log{Title: "Warnings and errors (shared)", Path: filepath.Join(own, logs.Errors), Lines: 100})
	}
	// The Go runtime writes crash reports through a descriptor it keeps.
	return append(out, status.Log{Title: "Crash reports", Path: filepath.Join(own, logs.Crashes), Lines: 200, Held: true})
}
