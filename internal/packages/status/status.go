package status

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/termux"
)

type report struct {
	packages *packages.Packages
}

// Register adds the programs rows to the tools section of host.
func Register(host *status.Status, pk *packages.Packages) {
	host.Register(report{packages: pk})
}

// Sections reports installed programs, PATH links, pinned image programs, and Termux closures.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	programs, err := r.packages.List(ask.Config)
	if err != nil {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{{Label: "Programs", Value: "Unavailable", Mark: status.Bad,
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
			item.Value += ", pinned " + strs.Filled(program.Pinned, program.Build)
		case packages.Broken:
			broken++
			item.Mark, item.Value = status.Bad, "Broken"
			item.Notes = []string{"Files are missing or broken. /programs check " + program.Name + " reinstalls it."}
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
		row.Value += ", " + strs.Number(float64(behind)) + " outdated"
	}
	rows := append([]status.Row{row}, r.path()...)
	if closures := r.packages.Closures(); len(closures) > 0 {
		rows = append(rows, termuxRow(closures))
	}
	return []status.Section{{Name: status.Tools, Rows: rows}}
}

// termuxRow summarizes Termux-installed packages and their library status.
func termuxRow(closures []packages.Closure) status.Row {
	row := status.Row{Label: "Termux", Value: strs.Count(len(closures), "program") + " from Termux", Mark: status.Good}
	for _, c := range closures {
		item := status.Row{Label: c.Name, Value: c.Version + ", " + strs.Count(len(c.Taken), "package") + ", " +
			strs.Count(len(c.Linked), "Termux library") + " linked"}
		if len(c.Foreign) > 0 {
			item.Value += ", " + strs.Count(len(c.Foreign), "file") + " skipped for mismatched architecture"
		}
		switch {
		case c.Broken != "":
			item.Mark, item.Notes = status.Bad, []string{strs.Full(c.Broken)}
			row.Mark = status.Bad
		case len(c.Wanted) > 0:
			item.Mark, item.Notes = status.Warn, []string{"Missing Termux packages: " + strs.And(c.Wanted) + ". Install with " +
				termux.Install(c.Wanted...) + "."}
			if row.Mark == status.Good {
				row.Mark = status.Warn
			}
		}
		row.Rows = append(row.Rows, item)
	}
	return row
}

// path reports PATH symlinks and image-pinned program versions.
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

// Logs returns paths to the most recent failed install step logs.
func (report) Logs(cfg *config.Config) []status.Log {
	kept := packages.Kept(cfg)
	var logs []status.Log
	for _, path := range kept[max(0, len(kept)-failedLogs):] {
		logs = append(logs, status.Log{Title: "Failed step " + strings.TrimSuffix(filepath.Base(path), ".log"), Path: path})
	}
	return logs
}

// failedLogs caps how many failed install logs are included in debug reports
const failedLogs = 3
