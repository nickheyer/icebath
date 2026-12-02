package status

import (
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

// How far back a process that ended without stopping is told of
const lately = 7 * 24 * time.Hour

type report struct {
	logs *logs.Logs
}

func Register(host *status.Status, lg *logs.Logs) {
	host.Register(report{logs: lg})
}

// The log files every feature names in the report of the install, as the logs host lists them and keeps them within their size
func Named(host *status.Status) func(cfg *config.Config) []logs.Named {
	return func(cfg *config.Config) []logs.Named {
		var out []logs.Named
		for _, file := range host.Logs(cfg) {
			out = append(out, logs.Named{Title: file.Title, Path: file.Path})
		}
		return out
	}
}

// The logs in the report of the install: in the full report where they are, what they keep and how, each log of icebath with its size and
// when it was written, the crash reports and the processes that ended without stopping; at every depth a log that can't be written and a
// process that ended without stopping lately
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var rows []status.Row
	for at, failure := range r.logs.Failing() {
		rows = append(rows, status.Row{Label: filepath.Base(at), Value: "Can't be written since " + failure.Since.Local().Format(time.DateTime),
			Mark: status.Bad, Notes: []string{strs.Sentence(failure.Err.Error()), "Its records are lost until it can be written again. " +
				"/doctor logs says why and what to do."}})
	}
	var ended []logs.Exit
	for _, exit := range r.logs.Exits() {
		if time.Since(exit.Found) < lately {
			ended = append(ended, exit)
		}
	}
	if len(ended) > 0 {
		row := status.Row{Label: "Ended without stopping", Value: strs.Count(len(ended), "process") + " in the last week", Mark: status.Warn,
			Notes: []string{"Each was killed, crashed or lost its computer. The log of icebath says what it did last."}}
		for _, exit := range ended {
			said := "started " + exit.Started.Local().Format(time.DateTime) + ", found gone " + exit.Found.Local().Format(time.DateTime)
			if exit.Crashed {
				said += ", crashed: crash.log holds what it said"
			}
			row.Rows = append(row.Rows, status.Row{Label: "icebath " + exit.Purpose + " " + exit.Version, Value: said})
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
		{Label: "Of no profile", Value: r.logs.Folder()},
		{Label: "Detail", Value: status.Chosen(cfg, logsconfig.Level)},
		{Label: "On the terminal", Value: r.terminal(cfg)},
		{Label: "Turned over at", Value: strs.Size(float64(cfg.GetInt(logsconfig.MaxSize))) + ", " +
			strs.Count(cfg.GetInt(logsconfig.Backups), "older file") + " kept"},
		{Label: "Kept apart", Value: apart(cfg)},
		{Label: "Read in chats", Value: status.Chosen(cfg, logsconfig.Chats)},
	}}
	for _, file := range r.logs.Catalog(cfg) {
		if !file.Own && file.Name != "crash" {
			continue
		}
		row := status.Row{Label: file.Title, Value: "Not written yet", Mark: status.Off}
		if !file.Written.IsZero() {
			row = status.Row{Label: file.Title, Value: strs.Size(float64(file.Size)) + ", written " + file.Written.Local().Format(time.DateTime)}
			if file.Older > 0 {
				row.Value += ", " + strs.Count(file.Older, "older file")
			}
		}
		if file.Name == "crash" && !file.Written.IsZero() && time.Since(file.Written) < lately {
			row.Mark = status.Warn
			row.Notes = []string{"A process of icebath crashed in the last week. /logs crash shows what it said as it died."}
		}
		files.Rows = append(files.Rows, row)
	}
	return []status.Section{{Name: status.Logs, Rows: append([]status.Row{files}, rows...)}}
}

// What On the terminal says, and what that comes to in this process as Detail stands while it leaves the terminal to itself
func (r report) terminal(cfg *config.Config) string {
	said := status.Chosen(cfg, logsconfig.Terminal)
	if cfg.GetString(logsconfig.Terminal) != "" {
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

// Parts whose records go to a file of their own too, in words
func apart(cfg *config.Config) string {
	parts := slices.Sorted(slices.Values(cfg.GetStringSlice(logsconfig.Apart)))
	if len(parts) == 0 {
		return "None"
	}
	return strings.Join(parts, ", ")
}

// The logs of icebath of the profile and of no profile, the log of every record of each shared whole beside the debug report, and the
// crash reports, whose end the report carries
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
