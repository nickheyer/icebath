package status

import (
	"context"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type projects struct {
	extensions *extensions.Extensions
}

// Whether the profile loads the extensions projects keep, and in the full report each it allowed or kept off, with where, and whether its
// code runs now
func (p projects) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	agreements := p.extensions.Agreements(cfg)
	on := extensions.ProjectsOn(cfg)
	if !on && len(agreements) == 0 {
		return nil
	}
	row := status.Row{Label: "Project extensions", Value: "Off", Mark: status.Off}
	if on {
		row.Value, row.Mark = strs.Count(len(agreements), "extension")+" in projects with a decision", status.Plain
	}
	if ask.Depth == status.Brief {
		if !on {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
	}
	running := map[string]bool{}
	for _, guest := range p.extensions.Placed(cfg.Profile()) {
		running[guest.Extension().Dir] = true
	}
	for _, a := range agreements {
		item := status.Row{Label: a.Name, Value: "Allowed in " + a.Root, Mark: status.Good}
		switch {
		case !a.On:
			item.Value, item.Mark = "Kept off in "+a.Root, status.Off
		case running[a.Dir]:
			item.Value += ", running"
		}
		item.Notes = append(item.Notes, "Its folder is "+a.Dir+".")
		row.Rows = append(row.Rows, item)
	}
	unasked := p.extensions.Unasked(cfg.Profile())
	for _, dir := range slices.Sorted(maps.Keys(unasked)) {
		row.Rows = append(row.Rows, status.Row{Label: dir, Value: "Waits for your word", Mark: status.Warn,
			Notes: []string{strs.Full(unasked[dir])}})
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
