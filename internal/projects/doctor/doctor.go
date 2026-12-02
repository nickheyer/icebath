package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	projects *projects.Projects
}

// Registers the check of the projects: their record, and the folders each names
func Register(host *doctor.Doctor, pj *projects.Projects) {
	host.Register(checks{projects: pj})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "projects.folders", Title: "Projects", Area: doctor.AreaStorage, Order: 30, Run: c.folders}}
}

// Whether the projects read, and every folder of a project that is not archived is there: a project whose main folder is gone starts its
// sessions nowhere, and one gone of the others leaves it out of its sessions; such a folder is taken out of its project on repair
func (c checks) folders(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.projects.List(false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The projects can't be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Fix or move away the file of the projects in the icebath folder."}}, nil
	}
	active, hasActive := c.projects.Active(cfg)
	var out []doctor.Finding
	for _, project := range listed {
		for i, folder := range project.Folders {
			if fsx.IsDir(folder.Path) {
				continue
			}
			finding := doctor.Finding{Status: doctor.Warn, Text: "A folder of the project " + project.Name + " is gone", Detail: folder.Path,
				Key: "gone:" + project.Slug + ":" + folder.Path, Fix: "Put the folder back, or take it out of the project in /projects."}
			if i == 0 {
				finding.Text = "The main folder of the project " + project.Name + " is gone"
				finding.Fix = "Put the folder back, or make another folder the main one in /projects."
				if hasActive && active.ID == project.ID {
					finding.Status = doctor.Fail
				}
			}
			if len(project.Folders) > 1 && i > 0 {
				id, path := project.ID, folder.Path
				finding.Repair = func(ctx context.Context) (string, error) {
					_, err := c.projects.RemoveFolder(ctx, id, path)
					return "Took " + path + " out of the project " + project.Name, err
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}
