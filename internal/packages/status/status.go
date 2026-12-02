package status

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termux"
)

type report struct {
	packages *packages.Packages
}

func Register(host *status.Status, pk *packages.Packages) {
	host.Register(report{packages: pk})
}

// The programs and Python sets icebath installs for its features, in the full report: how many the profile uses, then each installed one
// with its version, those behind their pin and those broken; the commands linked onto PATH, the programs the image pins, and on a phone
// the programs from Termux's repository
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	programs, err := r.packages.List(ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{{Label: "Programs", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	row := status.Row{Label: "Programs", Mark: status.Good}
	installed, behind, broken := 0, 0, 0
	for _, program := range programs {
		item := status.Row{Label: program.Title, Value: program.Version}
		switch program.Standing {
		case packages.Absent, packages.Unsupported:
			continue
		case packages.Outdated:
			behind++
			item.Mark = status.Warn
			item.Value += ", " + strs.Filled(program.Pinned, program.Build) + " is pinned"
		case packages.Broken:
			broken++
			item.Mark, item.Value = status.Bad, "Broken"
			item.Notes = []string{"Its files are gone or no longer run. Install it again in /programs."}
		}
		installed++
		if program.Python {
			item.Value = strings.TrimPrefix(item.Value+", Python set", ", ")
		}
		if !program.Used {
			item.Value += ", not used by this profile"
		}
		row.Rows = append(row.Rows, item)
	}
	row.Value = strs.Count(installed, "program") + " installed"
	switch {
	case broken > 0:
		row.Mark = status.Bad
		row.Value += ", " + strs.Number(float64(broken)) + " broken"
	case behind > 0:
		row.Mark = status.Warn
		row.Value += ", " + strs.Number(float64(behind)) + " behind the pin"
	}
	rows := append([]status.Row{row}, r.path()...)
	if closures := r.packages.Closures(); len(closures) > 0 {
		rows = append(rows, termuxRow(closures))
	}
	return []status.Section{{Name: status.Tools, Rows: rows}}
}

// On a phone, the programs installed from Termux's repository: each with its version, the packages its closure took and the libraries it
// links from the phone's Termux, and what it lacks
func termuxRow(closures []packages.Closure) status.Row {
	row := status.Row{Label: "Termux", Value: strs.Count(len(closures), "program") + " from its repository", Mark: status.Good}
	for _, c := range closures {
		item := status.Row{Label: c.Name, Value: c.Version + ", " + strs.Count(len(c.Taken), "package") + " taken, " +
			strs.Count(len(c.Linked), "library") + " of Termux linked"}
		if len(c.Foreign) > 0 {
			item.Value += ", " + strs.Count(len(c.Foreign), "file") + " for another processor left aside"
		}
		switch {
		case c.Broken != "":
			item.Mark, item.Notes = status.Bad, []string{strs.Full(c.Broken)}
			row.Mark = status.Bad
		case len(c.Wanted) > 0:
			item.Mark, item.Notes = status.Warn, []string{"Needs " + strs.And(c.Wanted) + " of Termux. Install them with " +
				termux.Install(c.Wanted...) + "."}
			if row.Mark == status.Good {
				row.Mark = status.Warn
			}
		}
		row.Rows = append(row.Rows, item)
	}
	return row
}

// The commands of the programs on PATH, each with the program it runs, and the programs the image pins with their versions
func (r report) path() []status.Row {
	var rows []status.Row
	links := r.packages.Links()
	onPath := status.Row{Label: "On PATH", Value: "Not linked", Mark: status.Off}
	if r.packages.Linking() {
		onPath.Value, onPath.Mark = strs.Count(len(links), "command")+" linked", status.Good
		if problems := r.packages.Unlinked(); len(problems) > 0 {
			onPath.Mark, onPath.Notes = status.Warn, problems
		}
	}
	for _, l := range links {
		onPath.Rows = append(onPath.Rows, status.Row{Label: l.Name, Value: l.Path() + " runs " + l.Target})
	}
	if len(links) > 0 || r.packages.Linking() {
		rows = append(rows, onPath)
	}
	shipped := r.packages.Shipped()
	if len(shipped) == 0 {
		return rows
	}
	pinned := status.Row{Label: "Pinned by the image", Value: strs.Count(len(shipped), "program"), Mark: status.Good}
	for _, name := range slices.Sorted(maps.Keys(shipped)) {
		item := status.Row{Label: name, Value: shipped[name].Version}
		if lost := r.packages.Lost(name); lost != "" {
			item.Mark, item.Notes = status.Bad, []string{lost}
			pinned.Mark = status.Bad
		}
		pinned.Rows = append(pinned.Rows, item)
	}
	return append(rows, pinned)
}

// Logs of the last steps of installs that failed, which the debug report carries the end of
func (report) Logs(cfg *config.Config) []status.Log {
	kept := packages.Kept(cfg)
	var logs []status.Log
	for _, path := range kept[max(0, len(kept)-failedLogs):] {
		logs = append(logs, status.Log{Title: "Failed step " + strings.TrimSuffix(filepath.Base(path), ".log"), Path: path})
	}
	return logs
}

// Logs of failed install steps the debug report carries, the newest
const failedLogs = 3
