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

// The report lists the processes that ended without stopping within this span
const lately = 7 * 24 * time.Hour

type report struct {
	logs *logs.Logs
}

func Register(host *status.Status, lg *logs.Logs) {
	host.Register(report{logs: lg})
}

// Named returns the log files that every feature lists for the install report. The logs host lists those files and keeps each within its
// size
func Named(host *status.Status) func(cfg *config.Config) []logs.Named {
	return func(cfg *config.Config) []logs.Named {
		var out []logs.Named
		for _, file := range host.Logs(cfg) {
			out = append(out, logs.Named{Title: file.Title, Path: file.Path})
		}
		return out
	}
}

// Sections returns the logs section for the install report. The full report gives the logs folders, what the logs keep and how, each
// icebath log with its size and last write, the crash reports and the processes that ended without stopping. Every depth reports a log
// that can't be written and a process that ended without stopping lately. A process that recorded why it ended gets a row apart from the
// processes that were killed, crashed or lost power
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
			row.Rows = append(row.Rows, status.Row{Label: "icebath " + exit.Kind() + " " + exit.Version, Value: said})
		}
		rows = append(rows, row)
	}
	if len(stopped) > 0 {
		row := status.Row{Label: "Processes that ended themselves", Value: strs.Count(len(stopped), "process") + " in the last week",
			Mark: status.Warn, Notes: []string{"Each process recorded why it ended, and the reason is under it. startup-watchdog.log in the " +
				"logs folder has the goroutine stacks for each stalled server start."}}
		for _, exit := range stopped {
			said := "started " + exit.Started.Local().Format(time.DateTime) + ", ended itself " +
				cmp.Or(exit.Exited, exit.Found).Local().Format(time.DateTime)
			row.Rows = append(row.Rows, status.Row{Label: "icebath " + exit.Kind() + " " + exit.Version, Value: said,
				Notes: []string{exit.Why() + "."}})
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
		if file.Name == "crash" && !file.Written.IsZero() && time.Since(file.Written) < lately {
			row.Mark = status.Warn
			row.Notes = []string{"An icebath process crashed in the last week. /logs crash shows its last output."}
		}
		files.Rows = append(files.Rows, row)
	}
	return []status.Section{{Name: status.Logs, Rows: append([]status.Row{files}, rows...)}}
}

// terminal returns the On the terminal setting. For Auto, it adds what the terminal shows in this process at the current Detail level:
// the whole log, only warnings and errors, or nothing
func (r report) terminal(cfg *config.Config) string {
	said := status.Chosen(cfg, logsconfig.Terminal)
	if cfg.GetString(logsconfig.Terminal) != logsconfig.Auto {
		return said
	}
	switch some, all := r.logs.Shown(cfg); {
	case all:
		return said + ", which shows the whole log now"
	case some:
		return said + ", which shows warnings and errors now"
	}
	return said + ", which shows nothing now"
}

// apart lists in words the parts that also write their records to a separate file
func apart(cfg *config.Config) string {
	parts := slices.Sorted(slices.Values(cfg.GetStringSlice(logsconfig.Apart)))
	return strings.Join(parts, ", ")
}

// Logs returns the logs that the debug report carries: the icebath log in full and the last warnings and errors, for the profile and for
// the shared folder, and the end of the crash reports
func (r report) Logs(cfg *config.Config) []status.Log {
	mine, own := r.logs.FolderOf(cfg.Profile()), r.logs.Folder()
	out := []status.Log{
		{Title: "icebath", Path: filepath.Join(mine, logs.Main), Whole: true},
		{Title: "Warnings and errors", Path: filepath.Join(mine, logs.Errors), Lines: 100},
	}
	if own != mine {
		out = append(out, status.Log{Title: "icebath, of no profile", Path: filepath.Join(own, logs.Main), Whole: true},
			status.Log{Title: "Warnings and errors, of no profile", Path: filepath.Join(own, logs.Errors), Lines: 100})
	}
	return append(out, status.Log{Title: "Crash reports", Path: filepath.Join(own, logs.Crashes), Lines: 200})
}
