package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	projects *projects.Projects
}

func Register(host *status.Status, pj *projects.Projects) {
	host.Register(report{projects: pj})
}

// The projects of this computer: the one the profile works in at every depth, and every project with its folders in the full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	row := status.Row{Label: "Project", Value: "None: sessions start in the folder they are opened in", Mark: status.Off}
	if active, ok := r.projects.Active(ask.Config); ok {
		row = status.Row{Label: "Project", Value: active.Name}
		if len(active.Folders) > 0 {
			row.Value += ", in " + active.Folders[0].Path
		}
	}
	if ask.Depth == status.Brief {
		if row.Mark == status.Off {
			return nil
		}
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
	}
	listed, err := r.projects.List(false)
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{row, {Label: "Projects", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	every := status.Row{Label: "Projects", Value: strs.Count(len(listed), "project")}
	for _, project := range listed {
		item := status.Row{Label: project.Name, Value: strs.Count(len(project.Folders), "folder")}
		for _, folder := range project.Folders {
			item.Rows = append(item.Rows, status.Row{Label: strs.Filled(folder.Label, "Folder"), Value: folder.Path})
		}
		every.Rows = append(every.Rows, item)
	}
	return []status.Section{{Name: status.Sessions, Rows: []status.Row{row, every}}}
}
