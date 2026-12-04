package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	generation *generation.Generation
}

func Register(host *status.Status, gn *generation.Generation) {
	host.Register(report{generation: gn})
}

// The services that make images and videos: the one that makes each now in the brief report, and every service with how it stands in the
// full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var rows []status.Row
	for _, kind := range []struct {
		kind  generation.Kind
		label string
	}{{generation.Image, "Images"}, {generation.Video, "Videos"}} {
		standing := r.generation.Standing(cfg, kind.kind)
		row := status.Row{Label: kind.label, Value: "Made by " + title(standing, standing.Serving()), Mark: status.Good}
		switch {
		case !generation.On(cfg, kind.kind):
			row.Value, row.Mark = "Turned off", status.Off
		case standing.Serving() == "":
			row.Value, row.Mark = "No service available", status.Warn
			if hindrance := standing.Hindrance(); hindrance != "" {
				row.Notes = []string{hindrance}
			}
		}
		if ask.Depth != status.Brief {
			for i, service := range standing.Services {
				state := standing.State(i)
				mark := status.Off
				switch state {
				case generation.InUse:
					mark = status.Good
				case generation.Ready, generation.Free:
					mark = status.Plain
				}
				row.Rows = append(row.Rows, status.Row{Label: service.Title, Value: state.String(), Mark: mark})
			}
		}
		rows = append(rows, row)
	}
	return []status.Section{{Name: status.Media, Rows: rows}}
}

// Title of the service of the name among those that make the kind, the name itself for one not among them
func title(standing generation.Standing, name string) string {
	for _, service := range standing.Services {
		if service.Name == name {
			return service.Title
		}
	}
	return strs.Filled(name, "nothing")
}
